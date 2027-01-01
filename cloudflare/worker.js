// Cloudflare Worker: receives GitHub webhooks, verifies the signature and
// pushes "push to default branch" events onto the JOBS queue.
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
  if (info.event !== "push") {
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

  info.repo = payload.repository.full_name; // "owner/name"
  info.ref = payload.ref;
  info.sha = payload.after;

  // Any branch of this repo. Forks never reach us: their pushes go to the
  // fork's own webhooks. Tags and branch deletions are ignored.
  if (!payload.ref || !payload.ref.startsWith("refs/heads/") || payload.deleted) {
    return reply(202, `ignored ref: ${payload.ref}`);
  }

  const job = { repo: info.repo, ref: info.ref, sha: info.sha, delivery: info.delivery };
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
