<p align="center">
  <img src="logo.svg" alt="Firefly logo" width="160">
</p>

<h1 align="center">Firefly</h1>

<p align="center">
  <b>On-demand GitHub Actions runners for machines the internet can't reach.</b><br>
  Every queued job sends a signal through the cloud; a one-job runner lights up on your hardware, then goes dark.
</p>

When GitHub queues a job for a self-hosted runner, it sends a `workflow_job` webhook. A Cloudflare Worker turns it into a queue message. A **master** on your network pulls the message and asks the right **slave** to start a one-job GitHub runner for it.

```
GitHub ──workflow_job webhook──▶ Cloudflare Worker ──▶ Cloudflare Queue
                                                            ▲ pull (outbound HTTPS)
                                                      master (host A)
                                                   POST /run │ (private network)
                                                ┌────────────┴────────────┐
                                           slave (B)                 slave (C)
                                                └─▶ one-job (JIT) GitHub runner per job
```

No inbound ports are needed: the master and the runners only make outbound calls.

## Layout

```
cloudflare/   Terraform for the queue + Worker; worker.js (checks signature, enqueues queued jobs)
master/       pulls from the queue, sends each job to the slave mapped to its repo
slave/        registers a JIT runner on GitHub, runs it in a fresh folder, deletes the folder
```

Run `make build` to get `bin/ci-master` and `bin/ci-slave`. Both are static Go binaries with no dependencies.

## How it works

1. **Worker:** verifies `X-Hub-Signature-256` and ignores everything except `workflow_job` events with action `queued` whose labels include `self-hosted`. For those it enqueues `{repo, job_id, run_id, workflow, job, branch, sha, labels}`.
2. **Master:** pulls messages and looks up the slave for `repo` in `ci-master.json`, then `POST`s the job to the slave's `/run`.
   * **2xx:** the message is acked (done).
   * **Network error or 5xx** (e.g. 503, all slots busy): the message is retried 30 s later, up to 20 times.
   * **4xx** (the slave will never take it, e.g. labels it doesn't have) **or unknown repo:** the message is dropped.
3. **Slave:** returns 422 if its `labels` don't cover the job's, and 503 if it's already running `max_runners` runners. Otherwise it:
   1. copies the runner template to `jobs/<owner>-<repo>-<id>/`, with a job-started hook (see [Security](#security-no-forks-nothing-to-configure-on-github))
   2. calls GitHub's `generate-jitconfig`
   3. runs `./run.sh --jitconfig ...`
4. **Runner:** takes one job from that repo and exits. The slave then deletes the folder.

One message = one job = one runner, so `needs:` chains, matrices and several workflows per push all work.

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
* **Events:** *Let me select individual events* → only **Workflow jobs** (untick *Pushes*)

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

Use any triggers you like (`push`, `pull_request`, `workflow_dispatch`, `needs:`, matrices). Just make `runs-on` match the slave's `labels`:

```yaml
on:
  push:
    branches: [master]
  pull_request:

jobs:
  test:
    runs-on: [self-hosted]
    container:
      image: golang:1.24
      options: --user 1001   # the ci uid
    steps:
      - uses: actions/checkout@v4
      - run: go test ./...

  deploy:
    needs: test
    if: github.event_name == 'push'   # deploy only after merging, not for PRs
    runs-on: [self-hosted]
    steps:
      - uses: actions/checkout@v4
      - run: docker build -t app . && docker rm -f app; docker run -d --name app app
```

* **`--user 1001`:** always set it. Without it, the job writes root-owned files the slave can't delete.
* **Images:** prefer Debian- or Ubuntu-based ones. Put extra tools in your own image rather than `apt-get` during the job.
* **Jobs that run Docker themselves** (`docker build`, deploys): leave out `container:`, so they use the host's Docker.

## Security: no forks, nothing to configure on GitHub

Before any step of a job runs, the runner calls a job-started hook that the slave wrote into its folder (`firefly-job-started.sh`, which runs `ci-slave -check-job`). The hook lives on your machine, so a workflow can't change it. It reads the event GitHub sends the runner and allows:

| Job triggered by | |
|---|---|
| `push` (any branch), `workflow_dispatch`, re-runs of those | ✅ only people with write access can do these |
| `pull_request` from a branch of the same repo | ✅ |
| `pull_request` from a fork | ❌ refused |
| anything else (`pull_request_target`, `issue_comment`, `schedule`, ...) | ❌ refused |

A refused job is marked failed at *Set up job*, and none of its steps run. Its runner is used up and exits, so other jobs aren't affected: every queued job gets its own runner.

Forks don't need their own check in the Worker: a fork's pushes go to the fork's webhooks, and its pull request jobs are stopped by the hook.

## Limitations

* **Idle runners.** If a job is cancelled before its runner picks it up, or the runner gets no job for another reason, it waits until `job_timeout_minutes`, holding a slot.
* **Dropped jobs.** A job a slave couldn't take after 20 retries (about 10 minutes, e.g. all slots busy) is dropped from the queue. Re-run it from the Actions tab to queue it again.
* **No cache between jobs** other than the Docker images on the host.
* **Trusted repos only.** `ci` is in the `docker` group, which is effectively root on the host. Only jobs from people with write access run (see [Security](#security-no-forks-nothing-to-configure-on-github)).
* **No auth between master and slave.** Keep port 8080 on a private network.

## Logs

| Component | Where |
|---|---|
| Worker | Cloudflare dashboard → *Workers & Pages → ci-webhook → Observability* (one JSON line per request), or `npx wrangler tail ci-webhook` |
| Master / slave | `journalctl -fu ci-master` / `journalctl -fu ci-slave` |
| Webhook deliveries | GitHub → *Settings → Webhooks → Recent Deliveries* (with Redeliver) |
