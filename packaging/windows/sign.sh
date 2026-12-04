#!/usr/bin/env bash
# Signs a Windows file with Ronja's code-signing certificate, when the release
# environment holds one (PFX_BASE64, PFX_PASSWORD). Without it the file stays
# unsigned and the job log says so: the certificate is bought separately, and
# building must not wait for it.
set -euo pipefail
file="$1"
if [[ -z "${PFX_BASE64:-}" ]]; then
  echo "::warning::Not code-signing $file: no certificate is configured (secret WINDOWS_SIGNING_CERT_PFX_BASE64). Windows will name no publisher for it."
  exit 0
fi
pfx="$RUNNER_TEMP/signing.pfx"
trap 'rm -f "$pfx"' EXIT
printf '%s' "$PFX_BASE64" | base64 -d > "$pfx"
signtool=$(ls -d "/c/Program Files (x86)/Windows Kits/10/bin/"*/x64/signtool.exe | sort -V | tail -n 1)
"$signtool" sign /fd SHA256 /td SHA256 /tr http://timestamp.digicert.com \
  /f "$(cygpath -w "$pfx")" /p "$PFX_PASSWORD" /d "Ronja Outpost" "$file"
"$signtool" verify /pa "$file"
echo "Signed $file."
