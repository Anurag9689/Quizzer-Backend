#!/usr/bin/env bash
set -euo pipefail

# Safe daily hot backup of SQLite WAL database, quiz JSONs, and uploaded media
# to a same-region Always Free GCS Standard bucket (us-central1, up to 5 GB free).
#
# Usage:
#   GCS_BACKUP_BUCKET=quizzer-backups-<project-id> ./deploy/backup-to-gcs.sh
#
# Recommended cron (root or quizzer user with gcloud/VM service account storage.objectCreator):
#   15 3 * * * GCS_BACKUP_BUCKET=quizzer-backups-<project-id> /opt/quizzer/backup-to-gcs.sh >> /var/log/quizzer-backup.log 2>&1

GCS_BACKUP_BUCKET="${GCS_BACKUP_BUCKET:?Set GCS_BACKUP_BUCKET to your GCS bucket name (without gs://)}"
DATA_DIR="${DATA_DIR:-/var/lib/quizzer}"
SQLITE_FILE="${SQLITE_FILE:-${DATA_DIR}/quizzer.db}"
TIMESTAMP="$(date -u +%Y%m%dT%H%M%SZ)"

TMP_DIR="$(mktemp -d /tmp/quizzer-backup.XXXXXX)"
cleanup() {
  rm -rf "${TMP_DIR}"
}
trap cleanup EXIT

if ! command -v sqlite3 >/dev/null 2>&1; then
  echo "ERROR: sqlite3 CLI is required for consistent WAL hot backups (apt-get install -y sqlite3)" >&2
  exit 1
fi

mkdir -p "${TMP_DIR}/payload"

if [[ -f "${SQLITE_FILE}" ]]; then
  # Online consistent backup (safe while quizzer-backend is actively writing in WAL mode)
  sqlite3 "${SQLITE_FILE}" ".timeout 5000" ".backup '${TMP_DIR}/payload/quizzer.db'"
else
  echo "WARN: SQLite DB not found at ${SQLITE_FILE}; backing up directories only"
fi

if [[ -d "${DATA_DIR}/quiz_jsons" ]]; then
  cp -a "${DATA_DIR}/quiz_jsons" "${TMP_DIR}/payload/quiz_jsons"
fi

if [[ -d "${DATA_DIR}/uploads" ]]; then
  cp -a "${DATA_DIR}/uploads" "${TMP_DIR}/payload/uploads"
fi

ARCHIVE="${TMP_DIR}/quizzer-backup-${TIMESTAMP}.tar.gz"
tar -C "${TMP_DIR}/payload" -czf "${ARCHIVE}" .

echo "[${TIMESTAMP}] Uploading $(du -h "${ARCHIVE}" | awk '{print $1}') backup to gs://${GCS_BACKUP_BUCKET}/backups/"
gcloud storage cp "${ARCHIVE}" "gs://${GCS_BACKUP_BUCKET}/backups/quizzer-backup-${TIMESTAMP}.tar.gz"
echo "[${TIMESTAMP}] Backup complete."
