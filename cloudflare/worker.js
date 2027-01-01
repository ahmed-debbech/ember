// Cloudflare Worker: receives GitHub webhooks, verifies the signature and
// puts every queued self-hosted job ("workflow_job" event, action "queued")
// onto the JOBS queue. One message = one job = one runner.
//
// Bindings (set by Terraform):
//   JOBS                  - queue binding
//   GITHUB_WEBHOOK_SECRET - the secret configured on the GitHub webhook

export default {
  async fetch(request, env) {
    // One log line per request (Workers Logs indexes the JSON fields).
    const info = {
      event: request.headers.get("X-GitHub-Event") || "",
      delivery: request.headers.get("X-GitHub-Delivery") || "",
    };
    const reply = (status, result) => {
      console.log(JSON.stringify({ ...info, status, result }));
      return new Response(result + "\n", { status });
    };

    try {
      return await handle(request, env, info, reply);
    } catch (err) {
      console.error(JSON.stringify({ ...info, status: 500, error: String(err), stack: err.stack }));
      return new Response("internal error\n", { status: 500 });
    }
  },
};

async function handle(request, env, info, reply) {
  if (request.method !== "POST") {
    return new Response("ok\n"); // health check, not logged
  }

  const body = await request.text();
  const signature = request.headers.get("X-Hub-Signature-256") || "";
  if (!(await verifySignature(env.GITHUB_WEBHOOK_SECRET, body, signature))) {
    return reply(401, signature ? "invalid signature" : "missing signature");
  }

  if (info.event === "ping") {
    return reply(200, "pong");
  }
  if (info.event !== "workflow_job") {
    return reply(202, `ignored event: ${info.event}`);
  }

  // GitHub sends either raw JSON ("application/json") or the JSON in a
  // "payload" form field ("application/x-www-form-urlencoded").
  let payload;
  try {
    const contentType = request.headers.get("Content-Type") || "";
    const json = contentType.includes("application/x-www-form-urlencoded")
      ? new URLSearchParams(body).get("payload")
      : body;
    payload = JSON.parse(json);
  } catch (err) {
    return reply(400, `cannot parse payload: ${err.message}`);
  }
  if (!payload.repository) {
    return reply(400, "payload has no repository");
  }

  const wj = payload.workflow_job;
  if (payload.action !== "queued" || !wj) {
    return reply(202, `ignored action: ${payload.action}`);
  }

  info.repo = payload.repository.full_name; // "owner/name"
  info.job = wj.name;
  info.branch = wj.head_branch;
  info.sha = wj.head_sha;
  info.labels = wj.labels || [];

  // Jobs for GitHub-hosted runners (e.g. "ubuntu-latest") aren't ours.
  if (!info.labels.some((l) => l.toLowerCase() === "self-hosted")) {
    return reply(202, "ignored job: not self-hosted");
  }

  // The event (push, pull_request, ...) isn't in this payload, so which jobs
  // may actually run is decided by the slave's job-started hook.
  const job = {
    repo: info.repo,
    job_id: wj.id,
    run_id: wj.run_id,
    workflow: wj.workflow_name,
    job: wj.name,
    branch: wj.head_branch,
    sha: wj.head_sha,
    labels: info.labels,
    delivery: info.delivery,
  };
  // "text" content type so HTTP pull consumers get the JSON as a plain string.
  await env.JOBS.send(JSON.stringify(job), { contentType: "text" });
  return reply(202, "queued");
}

// verifySignature checks GitHub's "sha256=<hex>" HMAC header.
// crypto.subtle.verify compares in constant time.
async function verifySignature(secret, body, header) {
  if (!secret || !header.startsWith("sha256=")) return false;
  const hex = header.slice("sha256=".length);
  if (hex.length !== 64 || !/^[0-9a-f]+$/i.test(hex)) return false;

  const sig = new Uint8Array(32);
  for (let i = 0; i < 32; i++) sig[i] = parseInt(hex.substr(i * 2, 2), 16);

  const enc = new TextEncoder();
  const key = await crypto.subtle.importKey(
    "raw",
    enc.encode(secret),
    { name: "HMAC", hash: "SHA-256" },
    false,
    ["verify"],
  );
  return crypto.subtle.verify("HMAC", key, sig, enc.encode(body));
}
