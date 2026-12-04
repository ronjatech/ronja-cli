#!/usr/bin/env bash
# Signs an outpost release's checksums file with Ronja's release key in AWS
# KMS, writing <file>.sig beside it: checksums.txt from GoReleaser's `signs:`
# (cli/.goreleaser.yaml), the MSI's .sha256 from cli_release.yml's msi job.
# The key is the one OUTPOST_RELEASE_KMS_KEY names, reached with the AWS
# credentials in the environment. The step fails unless the signature
# verifies against the release keys committed in internal/outpost/releasekeys.go.
set -euo pipefail
file="$1"
refuse() {
  echo "::error title=Outpost release not signed::Not signing $file: $1 A release is not published unsigned. See \"The release signing keys\" in cli/README.md." >&2
  exit 1
}
[[ -n "${OUTPOST_RELEASE_KMS_KEY:-}" ]] || refuse "OUTPOST_RELEASE_KMS_KEY, the KMS key to sign with, is not set."
[[ -n "${AWS_ACCESS_KEY_ID:-}" && -n "${AWS_SECRET_ACCESS_KEY:-}" ]] || refuse "there are no AWS credentials (AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY) in the environment."

cli="$(dirname "$0")/.."
abs="$(cd "$(dirname "$file")" && pwd)/$(basename "$file")"
msg="$(mktemp)"
trap 'rm -f "$msg"' EXIT
go -C "$cli" run ./internal/outpost/releasesign message "$abs" >"$msg"
size=$(wc -c <"$msg" | tr -d ' ')
# KMS signs at most 4096 bytes in RAW mode; a larger message would need its
# digest signed, which is not the pure Ed25519 an outpost checks.
((size <= 4096)) || refuse "the message to sign is $size bytes, over the 4096 bytes KMS signs whole."

# aws is a Windows program under Git Bash, which does not translate a path
# inside fileb://.
msgpath="$msg"
if command -v cygpath >/dev/null 2>&1; then msgpath="$(cygpath -m "$msg")"; fi
sig=$(aws kms sign --key-id "$OUTPOST_RELEASE_KMS_KEY" --message "fileb://$msgpath" \
  --message-type RAW --signing-algorithm ED25519_SHA_512 --query Signature --output text) ||
  refuse "KMS did not sign with $OUTPOST_RELEASE_KMS_KEY (above)."
printf '%s\n' "${sig//[$'\r\n']/}" >"$abs.sig"
if ! go -C "$cli" run ./internal/outpost/releasesign verify "$abs"; then
  rm -f "$abs.sig"
  refuse "KMS signed with $OUTPOST_RELEASE_KMS_KEY, but the signature does not verify against the committed release keys (above)."
fi
