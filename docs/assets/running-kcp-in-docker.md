# Running kcp in Docker

kcp is published as a multi-arch image (`linux/amd64` + `linux/arm64`) at
`confluentinc/kcp`. `docker pull` auto-selects the right architecture, so the
same commands work on Linux, macOS (Intel + Apple Silicon), and Windows (via
Docker Desktop / WSL2). There is no Windows-specific image — Windows hosts run
the Linux image through their Linux backend.

For the scanning workflow itself (credentials, `scan clusters`, and the optional
schema registry and connector scans), see [Getting started](getting-started.md).
This page covers running those same commands in a container.

## Pull

```bash
docker pull confluentinc/kcp:latest        # or a pinned tag, e.g. :0.9.3
```

## AWS credentials

MSK commands (`discover`, `scan clusters --source-type msk`) call AWS, so the
container needs AWS credentials. A container can't reach your shell environment,
your SSO session, or a helper like `granted` — it can only read a **credentials
file you mount in**. So the rule is simple: give the container a credentials
*file*.

**If you already have static keys** — plain `aws configure`, or a helper
configured to write `~/.aws/credentials` — you're set; skip to [Run](#run) and
mount the file as shown there.

**If you use AWS SSO / `granted` / `assume`**, your credentials live in your
shell or are minted on demand, so there is no static file to mount yet. Flatten
your active credentials into a static profile once, on the host:

```bash
# Resolve your SSO/assume profile's current creds (this runs your helper, e.g. granted):
eval "$(aws configure export-credentials --profile <your-sso-profile> --format env)"

# Write them as a static profile named "kcp" into ~/.aws/credentials:
aws configure set aws_access_key_id     "$AWS_ACCESS_KEY_ID"     --profile kcp
aws configure set aws_secret_access_key "$AWS_SECRET_ACCESS_KEY" --profile kcp
aws configure set aws_session_token     "$AWS_SESSION_TOKEN"     --profile kcp
```

That adds a `[kcp]` block to `~/.aws/credentials`:

```ini
[kcp]
aws_access_key_id = ASIA...
aws_secret_access_key = ...
aws_session_token = ...
```

> **These are temporary credentials** — the key id starts with `ASIA` and they
> expire after a few hours. When a command starts failing with an expired-token
> error, re-run the three `aws configure set` commands to refresh the `[kcp]`
> profile. A mounted file is a static snapshot; unlike kcp run natively, it does
> not auto-refresh.

## Run

kcp reads and writes its state files (`kcp-state.json`, `msk-credentials.yaml`)
in the working directory. In a container you (1) bind-mount a working directory
and (2) mount the AWS credentials file you prepared above and point the AWS SDK
at it:

```bash
docker run --rm \
  -v "$HOME/.aws/credentials:/aws/credentials:ro" \
  -e AWS_SHARED_CREDENTIALS_FILE=/aws/credentials -e AWS_PROFILE=kcp -e AWS_REGION=us-east-1 \
  -v "$PWD:/work" -w /work \
  --user "$(id -u):$(id -g)" \
  confluentinc/kcp:latest discover --region us-east-1
```

- `-v "$HOME/.aws/credentials:/aws/credentials:ro"` + `AWS_SHARED_CREDENTIALS_FILE`
  hand the container your AWS keys as a read-only file; `AWS_PROFILE=kcp` selects
  the profile from [AWS credentials](#aws-credentials). Mounting only the
  credentials *file* keeps the container away from `~/.aws/config` and any
  `credential_process`/SSO setup it can't use anyway.
- `-v "$PWD:/work" -w /work` persists the state file and lets you read the
  generated reports/Terraform on your host afterward.
- `--user "$(id -u):$(id -g)"` keeps files the container writes owned by you
  (the image runs as a non-root user, uid 65532, by default).

Subsequent commands reuse the mounted state file:

```bash
docker run --rm -v "$PWD:/work" -w /work --user "$(id -u):$(id -g)" \
  confluentinc/kcp:latest report plan --state-file kcp-state.json
```

### Make it feel native (optional)

Typing the full `docker run` line every time is tedious. Wrap the plumbing in a
shell alias and then use `kcp` as if it were installed locally:

```bash
alias kcp='docker run --rm -v "$HOME/.aws/credentials:/aws/credentials:ro" -e AWS_SHARED_CREDENTIALS_FILE=/aws/credentials -e AWS_PROFILE=kcp -e AWS_REGION=us-east-1 -v "$PWD:/work" -w /work --user "$(id -u):$(id -g)" confluentinc/kcp:0.9.3'

# now, for example:
kcp discover --region us-east-1
```

Because the alias is single-quoted, `$PWD` and `$(id -u)` are re-evaluated every
time you run `kcp`, so it always mounts your current directory. Add the line to
your `~/.bashrc` / `~/.zshrc` to make it permanent.

## Scanning an Apache Kafka (non-MSK) cluster

Apache Kafka sources don't use AWS, so drop the AWS-credentials mount and instead
hand kcp an `apache-kafka-credentials.yaml` you author yourself (schema and examples:
[Apache Kafka configuration → Credentials](apache-kafka-configuration/credentials.md)).
Keep that file in the mounted working directory so the container can read it:

```bash
docker run --rm -v "$PWD:/work" -w /work --user "$(id -u):$(id -g)" \
  confluentinc/kcp:latest scan clusters \
    --source-type apache-kafka \
    --state-file kcp-state.json \
    --credentials-file apache-kafka-credentials.yaml
```

Two container-specific gotchas:

- **The container must be able to reach your brokers.** The `bootstrap_servers`
  in the credentials file must be routable *from inside the container*. If the
  brokers run on the Docker host, use the host's real hostname/IP (on Docker
  Desktop, `host.docker.internal`); on Linux you can add `--network host`.
- **TLS/mTLS files must be mounted, with in-container paths.** If the credentials
  file points at a truststore or client keystore, copy those into the mounted
  directory and reference them by their path *inside* the container (e.g.
  `/work/truststore.jks`) — a host path like `/Users/you/...` won't exist in the
  container.

## The web UI (`kcp ui`)

`kcp ui` binds to `localhost` by default, which a container can't expose to the
host. Pass `--host 0.0.0.0` so the server listens on the container's network
interface, and publish the port to your host's **loopback** so it stays off your
network:

```bash
docker run --rm --publish 127.0.0.1:5556:5556 -v "$PWD:/work" -w /work --user "$(id -u):$(id -g)" \
  confluentinc/kcp:latest ui --host 0.0.0.0 --state-file kcp-state.json
```

Then open `http://localhost:5556` in your browser.

`--publish` is a Docker option, so it goes before the image name. `--host` and
`--state-file` belong to kcp, so they go after `ui`.

### Keep the UI on your machine

`kcp ui` has **no authentication**: anyone who can reach it has full access to
your state file (clusters, costs, topology) and the asset-generation wizard.
`--host 0.0.0.0` makes the server listen on *every* interface inside the container,
so the address you publish decides who can reach it:

- **Publish to loopback.** Use `--publish 127.0.0.1:<port>:<port>`. Only your own
  machine can connect.
- **Don't publish to other addresses.** A publish without the `127.0.0.1` prefix
  (for example `--publish 5556:5556`) binds every host interface and exposes the UI
  to your whole network. On Linux, Docker publishes ports through its own firewall
  rules, so a host firewall such as `ufw` might not block a published port.
- **The port is not a security control.** A non-default port is obscurity, not
  protection. kcp prints a warning whenever it binds a non-local host, but it can't
  see how Docker publishes the port.

Publishing to loopback keeps other machines out, but a web page in your own browser
can still try to read a local server by pointing its own domain name at
`127.0.0.1` (DNS rebinding). To block this, the UI answers only requests addressed
to `localhost` or a loopback IP address such as `127.0.0.1` or `::1`, and refuses any
other host name with a 403 error. Open the UI as `http://localhost:<port>`, even
though the server inside the container listens on `0.0.0.0`. A browser shows a short
page that names the address to use.

This check has limits. It doesn't replace publishing to loopback, because a client
on your network can send any host name. It also doesn't stop a web page from
sending requests to `http://localhost:<port>` that it can't read the response to.

`--host` accepts `localhost`, a loopback IP address, `0.0.0.0`, and `::`. kcp
rejects any other value, such as the address of a network interface, at startup.
Opening the UI from another machine isn't supported.

To run on a non-default port, set the same value in both places — the publish
mapping and `--port`:

```bash
docker run --rm --publish 127.0.0.1:8080:8080 -v "$PWD:/work" -w /work --user "$(id -u):$(id -g)" \
  confluentinc/kcp:latest ui --host 0.0.0.0 --port 8080 --state-file kcp-state.json
```

## Mirroring into JFrog Artifactory (locked-down networks)

If your network cannot reach Docker Hub directly, mirror the image through an
Artifactory **remote Docker repository** pointed at `registry-1.docker.io`,
then pull from your internal virtual repo:

```bash
docker pull your-artifactory.example.com/docker-remote/confluentinc/kcp:0.9.3
```

## Verifying provenance (optional)

Published images are signed with [cosign](https://docs.sigstore.dev/) (keyless)
by the kcp release pipeline, which runs in Confluent's Semaphore CI. Before
trusting an image you can verify it carries a signature from that pipeline:

```bash
cosign verify confluentinc/kcp:0.9.3 \
  --certificate-identity <SIGNING_IDENTITY> \
  --certificate-oidc-issuer <OIDC_ISSUER>
```

Pin `<SIGNING_IDENTITY>` and `<OIDC_ISSUER>` to the exact values the first
signed release produces. The pipeline authenticates through GCP
workload-identity federation, so the expected values are the issuer
`https://accounts.google.com` and the identity
`semaphore-kcp-release@kcp-prod.iam.gserviceaccount.com` — confirm both against
the first published signature before relying on them.

Never use a `.*`/wildcard identity or issuer pattern: a wildcard accepts a
signature from any signer and verifies nothing.
