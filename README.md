# selfhosted-runner

On-demand GitHub Actions runners on machines that aren't reachable from the internet.

A push to a repo's default branch triggers a GitHub webhook. A Cloudflare Worker turns it into a queue message. A **master** on your network pulls the message and asks the right **slave** to start a one-job GitHub runner.

```
GitHub ──push webhook──▶ Cloudflare Worker ──▶ Cloudflare Queue
                                                    ▲ pull (outbound HTTPS)
                                              master (host A)
                                           POST /run │ (private network)
                                        ┌────────────┴────────────┐
                                   slave (B)                 slave (C)
                                        └─▶ one-job (JIT) GitHub runner per push
```

No inbound ports are needed: the master and the runners only make outbound calls.

## Layout

```
cloudflare/   Terraform for the queue + Worker; worker.js (checks signature, enqueues pushes)
master/       pulls from the queue, sends each job to the slave mapped to its repo
slave/        registers a JIT runner on GitHub, runs it in a fresh folder, deletes the folder
```

Run `make build` to get `bin/ci-master` and `bin/ci-slave`. Both are static Go binaries with no dependencies.

## How it works

1. **Worker:** verifies `X-Hub-Signature-256` and ignores everything except pushes to the default branch. For those it enqueues `{repo, ref, sha, delivery}`.
2. **Master:** pulls messages and looks up the slave for `repo` in `master.json`, then `POST`s the job to the slave's `/run`.
   * **2xx:** the message is acked (done).
   * **Error or 503:** the message is retried 30 s later, up to 20 times.
   * **Unknown repo:** the message is dropped.
3. **Slave:** if it's already running `max_runners` runners, it returns 503. Otherwise it:
   1. copies the runner template to `jobs/<owner>-<repo>-<id>/`
   2. calls GitHub's `generate-jitconfig`
   3. runs `./run.sh --jitconfig ...`
4. **Runner:** takes one job from that repo and exits. The slave then deletes the folder.

## Setup

### 1. Cloudflare

Create an API token with **Workers Scripts: Edit** and **Queues: Edit**. Then:

```bash
cd cloudflare
cp terraform.tfvars.example terraform.tfvars   # token, account_id, github_webhook_secret
terraform init && terraform apply
```

* **`account_id`:** the 32-character hex in the dashboard URL (`dash.cloudflare.com/<account_id>/...`).
* **`github_webhook_secret`:** any random string, e.g. from `openssl rand -hex 32`.
* **Outputs:** `queue_id` goes into `master.json`. The Worker URL is `https://ci-webhook.<your-subdomain>.workers.dev`.

Keep `terraform.tfstate` safe and out of git, because it contains the webhook secret.

### 2. Tokens

| For | Token |
|---|---|
| Master | Cloudflare API token with only **Queues: Edit** |
| Slaves | GitHub fine-grained PAT, with **Administration: Read and write** on the repos |

### 3. GitHub webhook

In each repo (or once at org level), go to *Settings → Webhooks → Add webhook*:

* **Payload URL:** the Worker URL
* **Content type:** `application/json`
* **Secret:** the same `github_webhook_secret`
* **Events:** just the push event

The first `ping` should show **200 pong** under *Recent Deliveries*.

### 4. Slaves (B, C)

The host needs Docker and the runner only; build tools come from the job's container image (see step 6). Give `ci` the **same uid (1001) on every slave**, so workflows can use `--user 1001`.

```bash
sudo useradd -m -u 1001 -s /bin/bash ci && sudo usermod -aG docker ci
sudo mkdir -p /opt/actions-runner/{template,jobs} /etc/ci && sudo chown -R ci /opt/actions-runner

# Runner template: extract once, never run config.sh in it
V=$(curl -s https://api.github.com/repos/actions/runner/releases/latest | grep -oP '"tag_name": "v\K[^"]+')
curl -L https://github.com/actions/runner/releases/download/v$V/actions-runner-linux-x64-$V.tar.gz \
  | sudo -u ci tar xz -C /opt/actions-runner/template
sudo /opt/actions-runner/template/bin/installdependencies.sh

# Slave
sudo cp ci-slave /usr/local/bin/
sudo install -o ci -m 600 slave.example.json /etc/ci/slave.json   # then edit it
sudo cp ci-slave.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now ci-slave
curl localhost:8080/healthz
```

| `slave.json` | Default | |
|---|---|---|
| `github_token` | — | The PAT from step 2 (required) |
| `max_runners` | `2` | Maximum number of jobs running in parallel; extra jobs get a 503 and are retried |
| `labels` | `self-hosted, linux, x64` | Must cover the workflow's `runs-on` |
| `job_timeout_minutes` | `60` | The runner is killed after this, whether it's busy or idle |
| `runner_template_dir` | `/opt/actions-runner/template` | |
| `runners_dir` | `/opt/actions-runner/jobs` | Per-job folders are created and deleted here |
| `listen` | `:8080` | |
| `github_api_url` | `https://api.github.com` | Change for GitHub Enterprise Server |
| `runner_group_id` | `1` | |

### 5. Master (A)

```bash
sudo useradd -m -s /bin/bash ci && sudo mkdir -p /etc/ci
sudo cp ci-master /usr/local/bin/
sudo install -o ci -m 600 master.example.json /etc/ci/master.json   # then edit it
sudo cp ci-master.service /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now ci-master
```

| `master.json` | Default | |
|---|---|---|
| `account_id`, `queue_id`, `api_token` | — | Required |
| `slaves` | — | `"owner/repo": "http://10.0.0.11:8080"`. `"*"` is the fallback. Matching is case-sensitive. |
| `retry_delay_seconds` | `30` | How long to wait before retrying a job a slave couldn't take |
| `poll_interval_seconds` | `5` | How long to sleep when the queue is empty |
| `batch_size` | `1` | Messages per pull |

The config is read at startup, so restart the master after editing it. The file must be plain JSON, with no comments.

### 6. Workflow

```yaml
on:
  push:
    branches: [master]

jobs:
  build:
    runs-on: [self-hosted]
    container:
      image: golang:1.24
      options: --user 1001   # the ci uid
    steps:
      - uses: actions/checkout@v4
      - run: go test ./...
```

* **`--user 1001`:** always set it. Without it, the job writes root-owned files the slave can't delete.
* **Images:** prefer Debian- or Ubuntu-based ones. Put extra tools in your own image rather than `apt-get` during the job.
* **Jobs that run Docker themselves** (`docker build`, deploys): leave out `container:`, so they use the host's Docker.

## Limitations

* **One runner per push.** A runner takes one job, so a push that starts several jobs (`needs:`, a matrix, or several workflows) runs only the first. The fix is to enqueue GitHub's `workflow_job` (queued) event instead of `push`; only `worker.js` would change.
* **Idle runners.** If a push starts no matching job, its runner idles until `job_timeout_minutes`.
* **No cache between jobs** other than the Docker images on the host.
* **Trusted repos only.** `ci` is in the `docker` group, which is effectively root on the host. Don't run jobs from fork PRs.
* **No auth between master and slave.** Keep port 8080 on a private network.

## Logs

| Component | Where |
|---|---|
| Worker | Cloudflare dashboard → *Workers & Pages → ci-webhook → Observability* (one JSON line per request), or `npx wrangler tail ci-webhook` |
| Master / slave | `journalctl -fu ci-master` / `journalctl -fu ci-slave` |
| Webhook deliveries | GitHub → *Settings → Webhooks → Recent Deliveries* (with Redeliver) |

## Troubleshooting

| Symptom | Fix |
|---|---|
| The delivery gets a 401 | The webhook secret doesn't match. Use *Change secret* on the webhook, then *Redeliver*. |
| The master logs `poll error: 401/403` | The master's token needs **Queues: Edit**. |
| `no slave configured for X` | Add the repo, or `"*"`, to `slaves`. |
| `jit config: 403/404` | The PAT lacks Administration access to that repo. |
| A runner starts but the job stays *Queued* | `runs-on` doesn't match `labels`. |
| `remove ...: permission denied` | A job's container ran as root. Add `--user 1001`, then `sudo rm -rf /opt/actions-runner/jobs/*`. |
| Docker `permission denied` inside a job | Add `ci` to the `docker` group and restart `ci-slave`. |

## Cost

Everything fits in Cloudflare's free plan:
* **Worker:** 100k requests a day.
* **Queues:** 10k operations a day, about 3 per push.

Cloudflare's docs don't say whether a poll that finds no messages counts as an operation. If it does, raise `poll_interval_seconds` to 15. Check the queue's metrics after the first day.
