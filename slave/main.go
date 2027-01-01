// slave listens for jobs from the master and starts an ephemeral (JIT)
// GitHub Actions runner for each one. Each runner gets its own folder, copied
// from a template install, takes exactly one job and exits; the folder is then
// deleted.
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

type Config struct {
	Listen      string `json:"listen"`
	GitHubToken string `json:"github_token"`
	GitHubAPI   string `json:"github_api_url"`
	// Extracted actions-runner that is copied for every job (never run directly).
	RunnerTemplate string `json:"runner_template_dir"`
	// Per-job runner folders are created (and deleted) in here.
	RunnersDir        string   `json:"runners_dir"`
	MaxRunners        int      `json:"max_runners"`
	Labels            []string `json:"labels"`
	RunnerGroupID     int      `json:"runner_group_id"`
	JobTimeoutMinutes int      `json:"job_timeout_minutes"`
}

type Job struct {
	Repo     string `json:"repo"`
	Ref      string `json:"ref"`
	SHA      string `json:"sha"`
	Delivery string `json:"delivery"`
}

var (
	cfg       Config
	slots     chan struct{} // one entry per running runner
	client    = &http.Client{Timeout: 30 * time.Second}
	repoRegex = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9_.-]+$`) // "owner/name"
	refRegex  = regexp.MustCompile(`^refs/heads/[A-Za-z0-9_./-]+$`)   // "refs/heads/master"
)

func main() {
	configPath := flag.String("config", "ci-slave.json", "path to config file")
	flag.Parse()

	data, err := os.ReadFile(*configPath)
	if err != nil {
		log.Fatalf("read config: %v", err)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		log.Fatalf("parse config: %v", err)
	}
	if cfg.GitHubToken == "" {
		log.Fatal("github_token is required")
	}
	if cfg.RunnerTemplate == "" {
		cfg.RunnerTemplate = "/home/ci/actions-runner/template"
	}
	if cfg.RunnersDir == "" {
		cfg.RunnersDir = "/home/ci/actions-runner/jobs"
	}
	if cfg.MaxRunners == 0 {
		cfg.MaxRunners = 2
	}
	if cfg.Listen == "" {
		cfg.Listen = ":8080"
	}
	if cfg.GitHubAPI == "" {
		cfg.GitHubAPI = "https://api.github.com"
	}
	if len(cfg.Labels) == 0 {
		cfg.Labels = []string{"self-hosted", "linux", "x64"}
	}
	if cfg.RunnerGroupID == 0 {
		cfg.RunnerGroupID = 1 // "Default" group
	}
	if cfg.JobTimeoutMinutes == 0 {
		cfg.JobTimeoutMinutes = 60
	}

	if _, err := os.Stat(filepath.Join(cfg.RunnerTemplate, "run.sh")); err != nil {
		log.Fatalf("runner template: %v (extract actions-runner into %s first)", err, cfg.RunnerTemplate)
	}
	if err := os.MkdirAll(cfg.RunnersDir, 0o755); err != nil {
		log.Fatalf("runners dir: %v", err)
	}
	cleanupLeftovers()
	slots = make(chan struct{}, cfg.MaxRunners)

	http.HandleFunc("POST /run", handleRun)
	http.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "ok, %d/%d runners busy\n", len(slots), cap(slots))
	})

	log.Printf("slave listening on %s, max %d runners, labels %v", cfg.Listen, cfg.MaxRunners, cfg.Labels)
	log.Fatal(http.ListenAndServe(cfg.Listen, nil))
}

func handleRun(w http.ResponseWriter, r *http.Request) {
	var job Job
	if err := json.NewDecoder(r.Body).Decode(&job); err != nil || !validRepo(job.Repo) || !refRegex.MatchString(job.Ref) {
		http.Error(w, "bad job", http.StatusBadRequest)
		return
	}

	// Take a runner slot, or tell the master to retry later.
	select {
	case slots <- struct{}{}:
	default:
		http.Error(w, "all runner slots busy", http.StatusServiceUnavailable)
		return
	}

	// Folder: <runners_dir>/<owner>-<repo>-<random id>
	id := randomID()
	dir := filepath.Join(cfg.RunnersDir, strings.ReplaceAll(job.Repo, "/", "-")+"-"+id)
	name := "local-runner-" + id // runner name shown in GitHub

	if err := createRunnerDir(dir, job); err != nil {
		os.RemoveAll(dir)
		<-slots
		log.Printf("%s: create runner dir: %v", job.Repo, err)
		http.Error(w, "create runner dir: "+err.Error(), http.StatusInternalServerError)
		return
	}

	// Register the runner now so a GitHub failure makes the master retry.
	runnerID, jitConfig, err := generateJITConfig(job.Repo, name)
	if err != nil {
		os.RemoveAll(dir)
		<-slots
		log.Printf("%s: jit config: %v", job.Repo, err)
		http.Error(w, "jit config: "+err.Error(), http.StatusBadGateway)
		return
	}

	log.Printf("%s@%.7s: starting runner %s in %s", job.Repo, job.SHA, name, dir)
	go func() {
		defer func() { <-slots }()
		runRunner(dir, jitConfig)
		// Ephemeral runners remove themselves after a job. If the runner was
		// killed (timeout) it is still registered, so clean it up.
		deleteRunner(job.Repo, runnerID)
		if err := os.RemoveAll(dir); err != nil {
			log.Printf("remove %s: %v (did a job container run as root? use `options: --user <ci uid>`)", dir, err)
		}
		log.Printf("%s@%.7s: runner %s finished, removed %s", job.Repo, job.SHA, name, dir)
	}()

	w.WriteHeader(http.StatusAccepted)
	fmt.Fprintf(w, "started runner %s\n", name)
}

// markerFile marks folders created by the slave, so only those get cleaned up.
const markerFile = ".ci-slave"

// createRunnerDir copies the runner template into a new folder.
// --reflink=auto makes the copy near-instant on btrfs/xfs.
func createRunnerDir(dir string, job Job) error {
	if err := os.Mkdir(dir, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, markerFile), nil, 0o644); err != nil {
		return err
	}
	out, err := exec.Command("cp", "-a", "--reflink=auto", cfg.RunnerTemplate+"/.", dir).CombinedOutput()
	if err != nil {
		return fmt.Errorf("cp: %v: %s", err, bytes.TrimSpace(out))
	}
	// handleRun checked repo and ref against strict regexes, so they can't break the quoting.
	hook := fmt.Sprintf(hookScript, job.Repo, job.Ref)
	return os.WriteFile(filepath.Join(dir, hookFile), []byte(hook), 0o755)
}

// hookFile is run by the runner on this host after GitHub assigns it a job,
// before any step of that job runs (ACTIONS_RUNNER_HOOK_JOB_STARTED). If it
// exits non-zero, GitHub marks the job failed and nothing from it runs.
//
// It only lets through the job this runner was started for: a push to the
// default branch of the repo. So a fork's pull request (or any other event)
// that lands on an idle runner is refused, with no repo settings needed.
const hookFile = "ember-job-started.sh"

const hookScript = `#!/bin/bash
# Written by ci-slave for one job. Runs before the job; non-zero = job refused.
want_repo='%s'
want_ref='%s'
if [ "$GITHUB_EVENT_NAME" != "push" ] || [ "$GITHUB_REPOSITORY" != "$want_repo" ] || [ "$GITHUB_REF" != "$want_ref" ]; then
  echo "ember: refused job: event=$GITHUB_EVENT_NAME repo=$GITHUB_REPOSITORY ref=$GITHUB_REF"
  echo "ember: this runner only runs pushes to $want_ref of $want_repo"
  exit 1
fi
echo "ember: job allowed: push to $want_ref of $want_repo"
`

// cleanupLeftovers removes runner folders left behind by a previous slave
// process (e.g. after a crash or reboot).
func cleanupLeftovers() {
	entries, _ := os.ReadDir(cfg.RunnersDir)
	for _, e := range entries {
		dir := filepath.Join(cfg.RunnersDir, e.Name())
		if _, err := os.Stat(filepath.Join(dir, markerFile)); err == nil {
			log.Printf("removing leftover runner folder %s", dir)
			if err := os.RemoveAll(dir); err != nil {
				log.Printf("remove %s: %v", dir, err)
			}
		}
	}
}

func randomID() string {
	b := make([]byte, 4)
	rand.Read(b)
	return hex.EncodeToString(b)
}

func validRepo(repo string) bool {
	return repoRegex.MatchString(repo) && !strings.HasSuffix(repo, "/.") && !strings.HasSuffix(repo, "/..")
}

// runRunner runs ./run.sh --jitconfig in dir and waits for it to exit.
func runRunner(dir, jitConfig string) {
	cmd := exec.Command(filepath.Join(dir, "run.sh"), "--jitconfig", jitConfig)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "ACTIONS_RUNNER_HOOK_JOB_STARTED="+filepath.Join(dir, hookFile))
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	// Own process group so we can kill run.sh and its children on timeout.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	if err := cmd.Start(); err != nil {
		log.Printf("start runner in %s: %v", dir, err)
		return
	}
	timer := time.AfterFunc(time.Duration(cfg.JobTimeoutMinutes)*time.Minute, func() {
		log.Printf("runner in %s hit %d min timeout, killing", dir, cfg.JobTimeoutMinutes)
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	})
	defer timer.Stop()

	if err := cmd.Wait(); err != nil {
		log.Printf("runner in %s exited: %v", dir, err)
	}
}

// generateJITConfig registers an ephemeral runner on the repo and returns its
// id and the encoded config to pass to run.sh.
func generateJITConfig(repo, name string) (int64, string, error) {
	reqBody := map[string]any{
		"name":            name,
		"runner_group_id": cfg.RunnerGroupID,
		"labels":          cfg.Labels,
		"work_folder":     "_work",
	}
	var out struct {
		Runner struct {
			ID int64 `json:"id"`
		} `json:"runner"`
		EncodedJITConfig string `json:"encoded_jit_config"`
	}
	err := githubAPI("POST", "/repos/"+repo+"/actions/runners/generate-jitconfig", reqBody, &out)
	return out.Runner.ID, out.EncodedJITConfig, err
}

func deleteRunner(repo string, id int64) {
	err := githubAPI("DELETE", fmt.Sprintf("/repos/%s/actions/runners/%d", repo, id), nil, nil)
	if err != nil && !bytes.Contains([]byte(err.Error()), []byte("404")) {
		log.Printf("%s: delete runner %d: %v", repo, id, err)
	}
}

func githubAPI(method, path string, reqBody any, out any) error {
	var body io.Reader
	if reqBody != nil {
		b, _ := json.Marshal(reqBody)
		body = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, cfg.GitHubAPI+path, body)
	req.Header.Set("Authorization", "Bearer "+cfg.GitHubToken)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: %s: %s", method, path, resp.Status, bytes.TrimSpace(data))
	}
	if out != nil {
		return json.Unmarshal(data, out)
	}
	return nil
}
