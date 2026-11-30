#!/usr/bin/env bash
# Put the Jolokia JVM agent at integration-tests/.cache/jolokia/jolokia-agent.jar,
# where the osk-scan and connect-scan compose files bind-mount it into their JVMs.
#
# The containers used to download the jar from Maven Central at startup. Maven
# Central rate-limits by IP (HTTP 429), and CI agents share egress IPs, so a
# throttled download left a broker or worker without its agent and the JVM refused
# to start. Fetching once on the host lets CI serve the jar from the Semaphore
# cache ('resolve jolokia agent' block) and lets local runs reuse it.
#
# A cached jar is reused only when its checksum matches, so a stale or corrupt
# cache entry is replaced rather than mounted.
set -euo pipefail

VERSION=1.7.2
SHA256=65d5645b07f7bdc22c7a1dbf060b5345b564674cc263d14f75ade2dabe80f1f2
URL="https://repo1.maven.org/maven2/org/jolokia/jolokia-jvm/${VERSION}/jolokia-jvm-${VERSION}.jar"

TESTS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEST_DIR="$TESTS_DIR/.cache/jolokia"
DEST="$DEST_DIR/jolokia-agent.jar"

sha256_of() {
  if command -v sha256sum > /dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  else
    shasum -a 256 "$1" | cut -d' ' -f1
  fi
}

if [ -f "$DEST" ] && [ "$(sha256_of "$DEST")" = "$SHA256" ]; then
  echo "Jolokia agent ${VERSION}: using cached $DEST"
  exit 0
fi

mkdir -p "$DEST_DIR"
tmp="$(mktemp "$DEST_DIR/jolokia-agent.XXXXXX")"
trap 'rm -f "$tmp"' EXIT

echo "Jolokia agent ${VERSION}: downloading $URL"
# curl's --retry covers 429 and 5xx, honours Retry-After, and otherwise backs off
# exponentially; --retry-max-time bounds the whole attempt.
curl -fsSL --connect-timeout 10 --max-time 120 \
  --retry 8 --retry-max-time 300 --retry-connrefused \
  "$URL" -o "$tmp"

actual="$(sha256_of "$tmp")"
if [ "$actual" != "$SHA256" ]; then
  echo "ERROR: Jolokia agent checksum mismatch (expected $SHA256, got $actual)" >&2
  exit 1
fi

# mktemp creates the file 0600; the containers run as a non-root user.
chmod 0644 "$tmp"
mv -f "$tmp" "$DEST"
trap - EXIT
echo "Jolokia agent ${VERSION}: saved to $DEST"
