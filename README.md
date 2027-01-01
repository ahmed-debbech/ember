<p align="center">
  <img src="logo.svg" alt="Ember logo" width="160">
</p>

<h1 align="center">Ember</h1>

<p align="center">
  <b>On-demand GitHub Actions runners for machines the internet can't reach.</b><br>
  A push sends a spark through the cloud; a one-job runner lights up on your hardware, then goes out.
</p>

A push to any branch of a repo triggers a GitHub webhook. A Cloudflare Worker turns it into a queue message. A **master** on your network pulls the message and asks the right **slave** to start a one-job GitHub runner.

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

1. **Worker:** verifies `X-Hub-Signature-256` and ignores everything except pushes to branches (no tags, no deletions). For those it enqueues `{repo, ref, sha, delivery}`.
2. **Master:** pulls messages and looks up the slave for `repo` in `ci-master.json`, then `POST`s the job to the slave's `/run`.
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
* **Outputs:** `queue_id` goes into `ci-master.json`. The Worker URL is `https://ci-webhook.<your-subdomain>.workers.dev`.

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

### 4. Slaves

Everything lives in the `ci` user's home: the binary, the unit file, the config and the runner folders. The host only needs Docker; build tools come from the job's container image (see step 6). Give `ci` the **same uid (1001) on every slave**, so workflows can use `--user 1001`.

```bash
sudo useradd -m -u 1001 -s /bin/bash ci && sudo usermod -aG docker ci

# From the repo, after `make build`:
sudo install -o ci -g ci bin/ci-slave slave/ci-slave.service slave/slave.example.json /home/ci/
sudo install -o ci -g ci -m 600 /home/ci/slave.example.json /home/ci/ci-slave.json   # then edit it

# Runner template: extract once, never run config.sh in it
sudo -u ci mkdir -p /home/ci/actions-runner/{template,jobs}
V=$(curl -s https://api.github.com/repos/actions/runner/releases/latest | grep -oP '"tag_name": "v\K[^"]+')
curl -L https://github.com/actions/runner/releases/download/v$V/actions-runner-linux-x64-$V.tar.gz \
  | sudo -u ci tar xz -C /home/ci/actions-runner/template
sudo /home/ci/actions-runner/template/bin/installdependencies.sh

sudo ln -s /home/ci/ci-slave.service /lib/systemd/system/ci-slave.service
sudo systemctl daemon-reload && sudo systemctl enable --now ci-slave
curl localhost:8080/healthz
```

| `ci-slave.json` | Default | |
|---|---|---|
| `github_token` | — | The PAT from step 2 (required) |
| `max_runners` | `2` | Maximum number of jobs running in parallel; extra jobs get a 503 and are retried |
| `labels` | `self-hosted, linux, x64` | Must cover the workflow's `runs-on` |
| `job_timeout_minutes` | `60` | The runner is killed after this, whether it's busy or idle |
| `runner_template_dir` | `/home/ci/actions-runner/template` | |
| `runners_dir` | `/home/ci/actions-runner/jobs` | Per-job folders are created and deleted here |
| `listen` | `:8080` | |
| `github_api_url` | `https://api.github.com` | Change for GitHub Enterprise Server |
| `runner_group_id` | `1` | |

### 5. Master

Same layout as the slaves, in `/home/ci`:

```bash
sudo useradd -m -s /bin/bash ci

# From the repo, after `make build`:
sudo install -o ci -g ci bin/ci-master master/ci-master.service master/master.example.json /home/ci/
sudo install -o ci -g ci -m 600 /home/ci/master.example.json /home/ci/ci-master.json   # then edit it

sudo ln -s /home/ci/ci-master.service /lib/systemd/system/ci-master.service
sudo systemctl daemon-reload && sudo systemctl enable --now ci-master
```

| `ci-master.json` | Default | |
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
    if: github.event_name == 'push'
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

## Security: your own pushes only, no forks

Nothing needs configuring on the GitHub repos. Two checks keep runners to pushes to your own repo's branches:

1. **The Worker** only queues signed pushes to branches. Pushes to forks go to the fork's own webhooks, never yours.
2. **The slave** writes a small job-started hook into every runner folder (`ember-job-started.sh`). GitHub's runner runs it on the host after a job is assigned, before any step. The hook refuses the job unless it's a `push` to the same repo and branch the runner was started for. A refused job is marked failed, and none of its steps run.

So a fork's pull request that lands on an idle runner fails at *Set up job*, whatever its workflow says. So do `pull_request_target`, manual runs, and jobs from a different branch than the runner was started for.

Optional extras: a ruleset on `master` (so only reviewed code reaches it) and the `if:` guard above (catches mistakes like a `pull_request:` trigger).

## Limitations

* **One runner per push.** A runner takes one job, so a push that starts several jobs (`needs:`, a matrix, or several workflows) runs only the first. The fix is to enqueue GitHub's `workflow_job` (queued) event instead of `push`; only `worker.js` would change.
* **Idle runners.** Every branch push starts a runner. If the push starts no matching job (e.g. the workflow has `branches: [master]` and you pushed `feature-x`), its runner idles until `job_timeout_minutes`, holding a slot. If another job (e.g. a fork PR) takes it and gets refused, the push's own job waits for a runner that never comes; push again (a re-run from the Actions tab starts no runner).
* **No cache between jobs** other than the Docker images on the host.
* **Trusted repos only.** `ci` is in the `docker` group, which is effectively root on the host. See [Security](#security-your-own-pushes-only-no-forks).
* **No auth between master and slave.** Keep port 8080 on a private network.

## Logs

| Component | Where |
|---|---|
| Worker | Cloudflare dashboard → *Workers & Pages → ci-webhook → Observability* (one JSON line per request), or `npx wrangler tail ci-webhook` |
| Master / slave | `journalctl -fu ci-master` / `journalctl -fu ci-slave` |
| Webhook deliveries | GitHub → *Settings → Webhooks → Recent Deliveries* (with Redeliver) |
