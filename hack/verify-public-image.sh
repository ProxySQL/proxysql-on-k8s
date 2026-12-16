#!/usr/bin/env bash
# Verify that an image on ghcr.io can be pulled without credentials.
#
# GHCR creates a package as private the first time it is pushed, and a private
# package answers an anonymous pull with DENIED. The operator chart defaults to
# ghcr.io/proxysql/proxysql-operator with no imagePullSecrets, so a private
# image breaks every default install with ImagePullBackOff. The release
# workflow runs this after pushing, so that state fails the release instead of
# shipping silently.
#
# Usage: hack/verify-public-image.sh ghcr.io/<owner>/<name>:<tag>
# Exit:  0 pullable anonymously, 1 not pullable, 2 bad usage.
set -euo pipefail

ref="${1:-}"
# ghcr.io/<owner>/<name>[/<name>...]:<tag>, every part nonempty. Mixed case is
# accepted here and lowercased below.
if [[ ! "$ref" =~ ^ghcr\.io/[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)+:[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$ ]]; then
  echo "usage: $0 ghcr.io/<owner>/<name>:<tag>" >&2
  exit 2
fi

path="${ref#ghcr.io/}"
repo="${path%:*}"
tag="${path##*:}"
repo="${repo,,}" # GHCR repository names are lowercase; github.repository_owner is not

# Anonymous pull token. GHCR refuses one (HTTP 403) for a private or missing
# package.
token=$(curl -fsS "https://ghcr.io/token?service=ghcr.io&scope=repository:${repo}:pull" 2>/dev/null |
  jq -r '.token // empty') || token=""

reason="anonymous pull token refused"
if [[ -n "$token" ]]; then
  code=$(curl -sS -o /dev/null -w '%{http_code}' \
    -H "Authorization: Bearer ${token}" \
    -H 'Accept: application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' \
    "https://ghcr.io/v2/${repo}/manifests/${tag}") || code=000
  if [[ "$code" == 200 ]]; then
    echo "ok: ghcr.io/${repo}:${tag} is pullable without credentials"
    exit 0
  fi
  reason="manifest request returned HTTP ${code}"
fi

owner="${repo%%/*}"
name="${repo#*/}"
echo "error: ghcr.io/${repo}:${tag} is not pullable without credentials: ${reason}." >&2
echo "If the push succeeded and the tag exists, the package is private. An org or package admin must make it" >&2
echo "public once: https://github.com/orgs/${owner}/packages/container/${name//\//%2F}/settings" >&2
echo "-> Danger Zone -> Change visibility -> Public." >&2
exit 1
