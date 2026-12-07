#!/usr/bin/env bash
set -euo pipefail

# Cross-compile Quizzer-Backend locally as a static linux/amd64 Go binary
# and deploy atomically to a GCP VM over free IAP SSH tunneling.
#
# Why local build + IAP SCP?
#   1. Keeps the 1 GB e2-micro RAM completely free (no Go toolchain or Docker build on VM).
#   2. Works seamlessly on an IPv6-only VM (even though github.com lacks IPv6).
#   3. Requires zero public SSH port (port 22 stays closed).
#
# Usage:
#   GCP_PROJECT=quizzer-prod GCP_ZONE=us-central1-a GCP_VM=quizzer-vm ./deploy/deploy-to-gcp.sh

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO_ROOT="$(cd "${SCRIPT_DIR}/.." && pwd)"

GCP_PROJECT="${GCP_PROJECT:?Set GCP_PROJECT (e.g. quizzer-prod)}"
GCP_ZONE="${GCP_ZONE:-us-central1-a}"
GCP_VM="${GCP_VM:-quizzer-vm}"

TMP_BIN="$(mktemp /tmp/quizzer-backend.XXXXXX)"
cleanup() {
  rm -f "${TMP_BIN}"
}
trap cleanup EXIT

echo "==> Building static linux/amd64 binary from ${REPO_ROOT}..."
(
  cd "${REPO_ROOT}"
  CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o "${TMP_BIN}" .
)
echo "    Built binary size: $(du -h "${TMP_BIN}" | awk '{print $1}')"

echo "==> Uploading binary to ${GCP_VM} (${GCP_ZONE}, project=${GCP_PROJECT}) via IAP..."
gcloud compute scp \
  --project="${GCP_PROJECT}" \
  --zone="${GCP_ZONE}" \
  --tunnel-through-iap \
  "${TMP_BIN}" \
  "${GCP_VM}:/tmp/quizzer-backend.new"

echo "==> Installing binary and restarting systemd service..."
gcloud compute ssh \
  --project="${GCP_PROJECT}" \
  --zone="${GCP_ZONE}" \
  --tunnel-through-iap \
  "${GCP_VM}" \
  --command='set -euo pipefail
sudo install -o quizzer -g quizzer -m 0755 /tmp/quizzer-backend.new /opt/quizzer/quizzer-backend
rm -f /tmp/quizzer-backend.new
sudo systemctl restart quizzer-backend
sleep 1
sudo systemctl is-active --quiet quizzer-backend
curl -fsS http://127.0.0.1:8080/health
echo ""'

echo "==> Deploy succeeded!"
