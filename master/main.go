// master pulls queued GitHub jobs from a Cloudflare Queue (HTTP pull consumer)
// and forwards each one to the slave machine responsible for that repo.
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"
)

type Config struct {
	AccountID           string `json:"account_id"`
	QueueID             string `json:"queue_id"`
	APIToken            string `json:"api_token"`
	BatchSize           int    `json:"batch_size"`
	PollIntervalSeconds int    `json:"poll_interval_seconds"`
	RetryDelaySeconds   int    `json:"retry_delay_seconds"`
	// Repo full name ("owner/name") -> slave base URL ("http://10.0.0.2:8080").
	// The key "*" is used for repos that are not listed.
	Slaves map[string]string `json:"slaves"`
}

// Job holds the fields of a queue message the master uses. The message itself
// is forwarded to the slave unchanged.
type Job struct {
	Repo string `json:"repo"`
	Job  string `json:"job"`
	SHA  string `json:"sha"`
}

type queueMessage struct {
	ID       string `json:"id"`
	Body     string `json:"body"`
	Attempts int    `json:"attempts"`
	LeaseID  string `json:"lease_id"`
}

var (
	cfg    Config
	client = &http.Client{Timeout: 15 * time.Second}
)

func main() {
	configPath := flag.String("config", "ci-master.json", "path to config file")
	flag.Parse()

	data, err := os.ReadFile(*configPath)
	if err != nil {
		log.Fatalf("read config: %v", err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Fatalf("parse config: %v", err)
	}
	if cfg.AccountID == "" || cfg.QueueID == "" || cfg.APIToken == "" {
		log.Fatal("account_id, queue_id and api_token are required")
	}
	if cfg.BatchSize == 0 {
		cfg.BatchSize = 1
	}
	if cfg.PollIntervalSeconds == 0 {
		cfg.PollIntervalSeconds = 5
	}
	if cfg.RetryDelaySeconds == 0 {
		cfg.RetryDelaySeconds = 30
	}

	log.Printf("master started, polling queue %s every %ds", cfg.QueueID, cfg.PollIntervalSeconds)
	for {
		n, err := pollOnce()
		if err != nil {
			log.Printf("poll error: %v", err)
		}
		// Keep draining while there are messages, otherwise wait.
		if err != nil || n == 0 {
			time.Sleep(time.Duration(cfg.PollIntervalSeconds) * time.Second)
		}
	}
}

// pollOnce pulls one batch, dispatches every message and acks/retries them.
// It returns the number of messages pulled.
func pollOnce() (int, error) {
	var pullResp struct {
		Success bool `json:"success"`
		Errors  []any
		Result  struct {
			Messages []queueMessage `json:"messages"`
		} `json:"result"`
	}
	pullReq := map[string]int{
		"batch_size":            cfg.BatchSize,
		"visibility_timeout_ms": 120_000,
	}
	if err := cfAPI("messages/pull", pullReq, &pullResp); err != nil {
		return 0, err
	}
	msgs := pullResp.Result.Messages
	if len(msgs) == 0 {
		return 0, nil
	}

	type lease struct {
		LeaseID      string `json:"lease_id"`
		DelaySeconds int    `json:"delay_seconds,omitempty"`
	}
	acks := []lease{}
	retries := []lease{}

	for _, m := range msgs {
		job, raw, err := decodeJob(m.Body)
		if err != nil {
			log.Printf("msg %s: dropping undecodable message: %v", m.ID, err)
			acks = append(acks, lease{LeaseID: m.LeaseID})
			continue
		}

		slave := cfg.Slaves[job.Repo]
		if slave == "" {
			log.Printf("msg %s: no slave configured for %s, dropping", m.ID, job.Repo)
			acks = append(acks, lease{LeaseID: m.LeaseID})
			continue
		}

		what := fmt.Sprintf("%s@%.7s job %q -> %s", job.Repo, job.SHA, job.Job, slave)
		retry, err := dispatch(slave, raw)
		if err != nil && retry {
			log.Printf("msg %s: %s failed (attempt %d), retrying: %v", m.ID, what, m.Attempts, err)
			retries = append(retries, lease{LeaseID: m.LeaseID, DelaySeconds: cfg.RetryDelaySeconds})
			continue
		}
		if err != nil {
			log.Printf("msg %s: %s refused, dropping: %v", m.ID, what, err)
			acks = append(acks, lease{LeaseID: m.LeaseID})
			continue
		}
		log.Printf("msg %s: %s ok", m.ID, what)
		acks = append(acks, lease{LeaseID: m.LeaseID})
	}

	ackReq := map[string]any{"acks": acks, "retries": retries}
	if err := cfAPI("messages/ack", ackReq, nil); err != nil {
		return len(msgs), fmt.Errorf("ack: %w", err)
	}
	return len(msgs), nil
}

// decodeJob parses a message body. The worker sends plain-text JSON, but we
// also accept base64 (what Cloudflare uses for "json"/"bytes" content types).
// It returns the parsed fields and the raw JSON.
func decodeJob(body string) (Job, []byte, error) {
	var job Job
	raw := []byte(body)
	if err := json.Unmarshal(raw, &job); err != nil {
		var b64err error
		raw, b64err = base64.StdEncoding.DecodeString(body)
		if b64err != nil {
			return job, nil, err
		}
		if err := json.Unmarshal(raw, &job); err != nil {
			return job, nil, err
		}
	}
	if job.Repo == "" {
		return job, nil, fmt.Errorf("missing repo")
	}
	return job, raw, nil
}

// dispatch asks the slave to start a runner for the job. retry is true when
// trying again later may help (network error, 5xx such as "slots busy");
// a 4xx means the slave will never take this job.
func dispatch(slaveURL string, job []byte) (retry bool, err error) {
	resp, err := client.Post(slaveURL+"/run", "application/json", bytes.NewReader(job))
	if err != nil {
		return true, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return resp.StatusCode >= 500, fmt.Errorf("slave returned %s: %s", resp.Status, bytes.TrimSpace(msg))
	}
	return false, nil
}

// cfAPI POSTs to the Cloudflare Queues API.
func cfAPI(path string, reqBody any, out any) error {
	url := fmt.Sprintf("https://api.cloudflare.com/client/v4/accounts/%s/queues/%s/%s", cfg.AccountID, cfg.QueueID, path)
	body, _ := json.Marshal(reqBody)
	req, _ := http.NewRequest("POST", url, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+cfg.APIToken)
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s: %s", resp.Status, bytes.TrimSpace(data))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}
