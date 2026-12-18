# selfhosted-runner

On-demand GitHub Actions self-hosted runners for machines that are **not reachable from the internet**.

A push to a repo's default branch (e.g. `master`) goes through Cloudflare to a queue. A small **master** process on your network pulls from that queue. It tells the right **slave** machine to start an ephemeral GitHub Actions runner. The runner picks up the workflow job, runs it once and removes itself.

```
 GitHub ──webhook──▶ Cloudflare Worker ──▶ Cloudflare Queue
 (push to master)    (verifies HMAC)          ▲
                                              │ HTTP pull (outbound only)
                                     ┌────────┴────────┐
                                     │ master (host A) │
                                     └───┬─────────┬───┘
                     POST /run {repo,sha}│         │  (plain HTTP, private network)
                               ┌─────────▼──┐  ┌───▼────────┐
                               │ slave (B)  │  │ slave (C)  │
                               └─────┬──────┘  └─────┬──────┘
                                     │ 1. copy runner template -> jobs/<owner>-<repo>-<id>/
                                     │ 2. generate-jitconfig + ./run.sh --jitconfig
                                     ▼                ▼
                         ephemeral GitHub Actions runner (one job, then exits)
                                     │ 3. folder deleted
```

Your network needs **no inbound ports open to the internet**. The master only makes outbound HTTPS calls to Cloudflare, and runners only make outbound calls to GitHub.

## Repository layout

```
cloudflare/                    everything that runs on Cloudflare, deployed with Terraform
  main.tf                      queue, HTTP pull consumer, Worker, workers.dev route
  variables.tf  outputs.tf
  terraform.tfvars.example     copy to terraform.tfvars and fill in
  worker.js                    the Worker: checks the GitHub signature, enqueues pushes
master/                        master program (host A)
  main.go                      polls the queue, maps repo -> slave, acks/retries
  master.example.json          config template
  ci-master.service            systemd unit
slave/                         slave program (hosts B, C, ...)
  main.go                      HTTP API, gets a GitHub JIT runner config, runs the runner
  slave.example.json           config template
  ci-slave.service             systemd unit
Makefile  go.mod               one Go module, builds both programs
```

Both Go programs use only the standard library.

## Setup at a glance

1. **Cloudflare:** `terraform apply` in `cloudflare/`, which creates the queue and the Worker.
2. **Cloudflare token:** create a Queues-only token for the master.
3. **GitHub webhook:** point it at the Worker URL.
4. **GitHub token:** create one that the slaves use to register runners.
5. **Slaves (B, C):** extract the runner, then install `ci-slave`.
6. **Master (A):** install `ci-master` and map each repo to a slave.
7. **Workflows:** use `runs-on: [self-hosted, ...]`.

The detailed steps follow.

## How a push flows

1. GitHub sends a `push` webhook to the Worker.
2. The Worker checks `X-Hub-Signature-256` against your secret. It ignores anything that is not a push to `repository.default_branch`. For a push to the default branch, it enqueues `{"repo":"owner/name","ref":...,"sha":...,"delivery":...}`.
3. The master pulls a batch from the queue (`/queues/{id}/messages/pull`). For each message it finds the slave for `repo` in `master.json`, then `POST`s the job to `http://slave:8080/run`.
   * If the slave answers 2xx, the message is **acked**.
   * If the slave is down, busy (503) or GitHub fails, the message is **retried** after `retry_delay_seconds`, up to 20 times (set in Terraform).
   * Messages for unknown repos, and messages that can't be parsed, are logged and acked (dropped).
4. The slave checks it has fewer than `max_runners` running. If not, it returns 503 so the master retries later. Otherwise it:
   1. copies the runner template into a new folder, `runners_dir/<owner>-<repo>-<random id>`
   2. calls `POST /repos/{repo}/actions/runners/generate-jitconfig` to register a one-job runner named `local-runner-<random id>`
   3. starts `./run.sh --jitconfig <cfg>` in that folder and answers 202

   If step 1 or 2 fails, the folder is deleted and the slave returns an error, so the master retries.
5. The runner connects to GitHub, picks up the queued workflow job, runs it and exits. The slave then deletes the runner registration (needed only if the runner was killed by the timeout) and **deletes the folder**. Logs and results stay in GitHub.

---

## Setup

### 0. Prerequisites

* A Cloudflare account. Workers and Queues are both available on the Workers Free plan.
* A **workers.dev subdomain**. If you have never used Workers, open *Workers & Pages* in the dashboard once and pick one.
* Terraform ≥ 1.5 on your workstation.
* Go ≥ 1.22 on your workstation to build. Machines A, B and C only need the binaries.

### Build and copy the binaries

```bash
make build                       # -> bin/ci-master, bin/ci-slave (static, for this machine's CPU)
scp bin/ci-master master/master.example.json master/ci-master.service  user@hostA:
scp bin/ci-slave  slave/slave.example.json   slave/ci-slave.service    user@hostB:
scp bin/ci-slave  slave/slave.example.json   slave/ci-slave.service    user@hostC:
```

For an ARM machine, build with `GOARCH=arm64`, for example `GOARCH=arm64 make build`.
The commands in steps 5 and 6 are run from the directory you copied the files into.

### 1. Cloudflare infrastructure (Terraform)

Create a Cloudflare API token for Terraform (*My Profile → API Tokens → Create Token → Custom*) with:

* Account → **Workers Scripts** → Edit
* Account → **Queues** → Edit

Then:

```bash
cd cloudflare
cp terraform.tfvars.example terraform.tfvars
# fill in cloudflare_api_token, account_id (see below)
# and github_webhook_secret, e.g. from: openssl rand -hex 32
terraform init
terraform apply
```

**Finding your account ID** (a 32-character hex string). Cloudflare moves it around in the UI, so use any of these:

* **Browser URL:** after logging in to the dashboard, the URL looks like `https://dash.cloudflare.com/<account_id>/home`. That first part of the path is your account ID.
* **Account menu:** on the account home page, open the `⋯` menu next to your account name and choose *Copy account ID*.
* **Workers & Pages** overview page: the account ID is shown in the right-hand column.
* **With the API token you just made:**
  ```bash
  curl -s -H "Authorization: Bearer $CF_TOKEN" https://api.cloudflare.com/client/v4/accounts | grep -o '"id":"[^"]*"'
  ```

Outputs:

* `queue_id`: goes into `master.json`.
* `webhook_url_hint`: the Worker URL, `https://ci-webhook.<your-subdomain>.workers.dev`. You can also find the exact URL in the dashboard under *Workers & Pages → ci-webhook*.

There is no build step, so Wrangler is **not** needed: Terraform uploads `cloudflare/worker.js` directly. To change the Worker, edit the file and run `terraform apply` again.

Quick check:

```bash
curl https://ci-webhook.<your-subdomain>.workers.dev/          # -> ok
curl -X POST https://ci-webhook.<your-subdomain>.workers.dev/  # -> 401 invalid signature
```

### 2. Cloudflare token for the master

Create a second, narrower API token with only:

* Account → **Queues** → Edit (pulling and acking messages need both read and write)

### 3. GitHub webhook

For each repo, go to *Settings → Webhooks → Add webhook*. For all repos at once, use the org settings instead.

* **Payload URL:** the Worker URL
* **Content type:** `application/json`
* **Secret:** the same `github_webhook_secret`
* **Events:** *Just the push event*

GitHub sends a `ping` right away, and it should show a green tick under *Recent Deliveries*.

### 4. GitHub token for the slaves

The slaves need a token that can register repo-level self-hosted runners. Use either:

* **Fine-grained PAT** (recommended): pick the repos, then *Repository permissions → Administration: Read and write*.
* **Classic PAT:** `repo` scope.

A GitHub App installation token works too, with the same permission, but you would need to rotate it yourself.

### 5. Slave machines (B, C, …)

Do this on each slave. Run everything as a **normal user**, because the runner refuses to run as root.

The runner is extracted **once** into a *template* folder. For every job, the slave copies the template into a new folder named `<owner>-<repo>-<random id>`, for example `/opt/actions-runner/jobs/my-org-backend-eab85f3c`. It runs the runner there and **deletes the folder** when the runner exits. Job logs and results stay in GitHub.

```bash
sudo useradd -m -s /bin/bash ci
sudo mkdir -p /opt/actions-runner/template /opt/actions-runner/jobs /etc/ci
sudo chown -R ci /opt/actions-runner

# Download the runner and extract it into the template folder.
# Get the current version from https://github.com/actions/runner/releases
V=$(curl -s https://api.github.com/repos/actions/runner/releases/latest | grep -oP '"tag_name": "v\K[^"]+')
curl -Lo /tmp/runner.tgz https://github.com/actions/runner/releases/download/v$V/actions-runner-linux-x64-$V.tar.gz
sudo -u ci tar xzf /tmp/runner.tgz -C /opt/actions-runner/template
sudo /opt/actions-runner/template/bin/installdependencies.sh
```

Do **not** run `config.sh` in the template, and don't put anything else in it, because it's copied as-is for every job. Copying takes a second or two. On btrfs or xfs the copy is near-instant, because the slave uses `cp --reflink=auto`.

Install whatever your jobs need on the host as well (Docker, compilers and so on).

Install the slave. The GitHub token goes in `slave.json`, so make that file readable by `ci` only:

```bash
sudo cp ci-slave /usr/local/bin/
sudo cp slave.example.json /etc/ci/slave.json        # edit it: github_token, max_runners, labels
sudo chown ci /etc/ci/slave.json && sudo chmod 600 /etc/ci/slave.json
sudo cp ci-slave.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now ci-slave
curl localhost:8080/healthz    # ok, 0/2 runners busy
```

`slave.json`:

| Field | Default | Meaning |
|---|---|---|
| `listen` | `:8080` | Address the slave listens on |
| `github_token` | — | Required. The token from step 4 |
| `github_api_url` | `https://api.github.com` | Change for GitHub Enterprise Server |
| `runner_template_dir` | `/opt/actions-runner/template` | The extracted runner that gets copied for each job |
| `runners_dir` | `/opt/actions-runner/jobs` | Where per-job folders are created and deleted |
| `max_runners` | `2` | Maximum number of jobs running in parallel on this machine |
| `labels` | `self-hosted, linux, x64` | Labels for the JIT runners. Your workflow's `runs-on` must match them. |
| `runner_group_id` | `1` | `1` is the Default group |
| `job_timeout_minutes` | `60` | The runner is killed after this, whether it is busy or idle |

### 6. Master machine (A)

```bash
sudo useradd -m -s /bin/bash ci; sudo mkdir -p /etc/ci
sudo cp ci-master /usr/local/bin/
sudo cp master.example.json /etc/ci/master.json      # edit it: account_id, queue_id, api_token, slaves
sudo chown ci /etc/ci/master.json && sudo chmod 600 /etc/ci/master.json
sudo cp ci-master.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now ci-master
journalctl -fu ci-master
```

`master.json`:

| Field | Default | Meaning |
|---|---|---|
| `account_id`, `queue_id` | — | Account ID: the same one you used for Terraform. Queue ID: the `queue_id` Terraform output. |
| `api_token` | — | Required. The Queues token from step 2 |
| `batch_size` | `10` | Messages per pull (max 100) |
| `poll_interval_seconds` | `5` | How long to sleep when the queue is empty |
| `retry_delay_seconds` | `30` | How long to wait before redelivering a message that failed |
| `slaves` | — | Maps `"owner/repo"` to a slave URL. `"*"` is the fallback for repos that are not listed. |

### 7. Workflows

Target the runner labels and trigger on the same branch:

```yaml
on:
  push:
    branches: [master]

jobs:
  build:
    runs-on: [self-hosted, linux, x64]
    steps:
      - uses: actions/checkout@v4
      - run: make test
```

Push to `master` and you should see, in order:

1. a delivery in GitHub (*Settings → Webhooks → Recent Deliveries*)
2. `-> http://... ok` in the master log (`journalctl -fu ci-master`)
3. `starting runner local-runner-<id> in /opt/actions-runner/jobs/<owner>-<repo>-<id>` in the slave log (`journalctl -fu ci-slave`)
4. the job running on runner `local-runner-<id>` in the repo's *Actions* tab
5. `runner ... finished, removed ...` in the slave log, after which the folder is gone

---

## Things to know

* **One runner per push.** Each runner is ephemeral and takes exactly **one job**. If a workflow on master has several jobs, or several workflows trigger on the same push, only one of them gets a runner. Keep the self-hosted work to a single job per push. If you need more, the clean fix is to have the Worker enqueue on GitHub's `workflow_job` event (`action == "queued"`) instead of `push`, which gives one runner per job. That only needs a small change in `cloudflare/worker.js`; the master and slave stay the same.
* **Idle runners.** If a push doesn't start any matching job (no workflow, a `paths:` filter, or labels that don't match), the runner waits idle until `job_timeout_minutes` and counts against `max_runners` that whole time. Set a timeout that fits your longest job.
* **Nothing is cached between jobs.** Each job starts in a fresh folder, so the checkout, downloaded actions and the `setup-*` tool cache (`_work/_tool`) are fetched again every time. If that's slow, use `actions/cache`, or install the tools on the host itself.
* **Leftover folders.** If the slave crashes or the machine reboots mid-job, a folder can be left behind. When the slave starts, it deletes any folder in `runners_dir` that contains its `.ci-slave` marker file. Nothing else in `runners_dir` is touched.
* **At-least-once delivery.** Cloudflare Queues can deliver a message twice, for example if the master crashes before acking. In that case an extra runner starts and idles until the timeout.
* **Retries.** If no slave can take a message after 20 retries (`max_retries` in `cloudflare/main.tf`, about 10 minutes at 30 s each), Cloudflare drops it. Raise the value, or add a dead-letter queue, if your slaves are often busy for longer.
* **No auth between master and slave.** This keeps the setup simple, but anyone who can reach a slave's port can make it register runners on any repo its GitHub token can access. Keep port 8080 on a private network, or firewall it so only host A can reach it.
* **Jobs run directly on the host** as user `ci`, not in a container. Only use these runners for repos you trust; don't run them on pull requests from forks.

## Cost

Everything fits in Cloudflare's **Workers Free** plan, and API tokens are free.

| Item | Free plan | Usage here |
|---|---|---|
| Worker requests | 100,000 / day | 1 per webhook delivery |
| Queue operations | 10,000 / day | about 3 per push (write, read, delete), plus 1 read per retry |
| Queue retention | 24 h (fixed) | Messages are consumed within seconds |

The master polls every `poll_interval_seconds` (5 s by default), which is about 17,000 pulls a day. Cloudflare's docs don't say whether a pull that returns no messages counts as an operation. After the first day, check the queue's metrics in the dashboard. If empty pulls do count, set `poll_interval_seconds` to `15` or more, which is about 5,800 pulls a day.

If you outgrow the free tier, Workers Paid costs $5/month and includes 1M queue operations a month, then $0.40 per extra million. It also gives 4 to 14 days of retention.

## Logs

| Component | Where |
|---|---|
| Worker | *Workers & Pages → ci-webhook → Observability* in the Cloudflare dashboard, for saved logs. For a live stream, use *Logs → Begin log stream* or `npx wrangler tail ci-webhook`. |
| Master | `journalctl -fu ci-master` on host A |
| Slave and runner output | `journalctl -fu ci-slave` on hosts B and C |
| Webhook deliveries | GitHub: *Settings → Webhooks → your hook → Recent Deliveries* (request, response and Redeliver) |

The Worker writes one JSON line per request, with what it decided:

```json
{"event":"push","delivery":"72d3...","repo":"my-org/backend","ref":"refs/heads/master","sha":"abc123...","status":202,"result":"queued"}
```

`result` is one of `queued`, `ignored ref: ...`, `ignored event: ...`, `invalid signature`, `missing signature`, `cannot parse payload: ...` or `pong`. If writing to the queue fails, the line has `status: 500` with `error` and `stack`, and GitHub shows the delivery as failed so you can redeliver it.

## Troubleshooting

| Symptom | Where to look |
|---|---|
| The GitHub delivery shows a red cross or a 401 | The webhook's Secret doesn't match `github_webhook_secret`, or it's empty. Re-enter it with *Change secret*, then *Redeliver*. |
| The delivery shows a 500 or `error code: 1101` | The Worker crashed. Check *Workers & Pages → ci-webhook → Metrics*. It's almost never the 10 ms CPU limit, because this Worker uses about 0.1 to 2.5 ms. |
| The delivery returns `ignored ref` | The push wasn't to the repo's default branch. |
| Nothing appears in the master log | Run `journalctl -u ci-master`. Look for `poll error: 401/403`, which means the token is missing *Queues: Edit*. |
| `no slave configured for owner/repo` | Add the repo, or a `"*"` fallback, to `slaves` in `master.json`. |
| `slave returned 503 all runner slots busy` | `max_runners` runners are already running. The message is retried after 30 s. Raise `max_runners` if the machine can take more. |
| `create runner dir: ... No space left` | Each job needs a full copy of the runner, about 250 MB, plus its checkout. Free up disk space under `runners_dir`. |
| `jit config: ... 403` or `404` in the slave log | The GitHub token lacks *Administration: Read and write* on that repo, or the repo name is wrong. |
| A runner starts but the job stays *Queued* | The workflow's `runs-on` labels don't match `labels` in `slave.json`. |
| `Must not run with sudo` | The slave runs as root. Run it as the `ci` user. |

## Development

```bash
make build                 # bin/ci-master, bin/ci-slave
go vet ./...
node --check cloudflare/worker.js
```

To try a slave locally without GitHub, set `github_api_url` to a fake server and point `runner_template_dir` at a directory with a dummy `run.sh`.
