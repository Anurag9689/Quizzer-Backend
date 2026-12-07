# Production Deployment Guide (Vercel + GCP Always Free)

This guide deploys **Quizzer-Frontend** on **Vercel Free (Hobby)** and **Quizzer-Backend** on **Google Cloud Always Free (`e2-micro`)** for **$0/month** (Option 1), with a low-cost IPv4 fallback (`~$3.65/month`, Option 2) and portable Docker/Cloud Run container instructions.

---

## Architecture (Option 1 — $0/month)

```text
Browser (IPv4 or IPv6)
  │
  ├──▶ Vercel Free (Hobby) ────────────────────────▶ https://yourdomain.com
  │      React + Vite SPA (vercel.json rewrites)
  │      Env: VITE_API_URL=https://api.yourdomain.com
  │
  └──▶ Cloudflare Free Proxy (Orange Cloud) ───────▶ https://api.yourdomain.com
         • Dual-stack IPv4 + IPv6 ingress            wss://api.yourdomain.com/ws
         • Full (Strict) TLS + WebSockets
         • Edge caching on /media/* (saves GCP egress)
               │ (IPv6 AAAA record -> GCP VM External IPv6)
               ▼
       GCP Always Free e2-micro (us-central1, 30 GB pd-standard, IPv6-only)
         ├── Native Caddy (~15 MB RAM, Cloudflare Origin Cert, 30 MB max upload)
         ├── Native systemd quizzer-backend (~21 MB RAM, GOMEMLIMIT=700MiB)
         ├── SQLite WAL + quiz_jsons/ + uploads/ on /var/lib/quizzer
         ├── 2 GB swapfile (safety net on 1 GB RAM)
         └── Daily hot backup ──▶ Always Free GCS (us-central1 Standard, 5 GB free, $0 egress)
```

### Why Native Binary + Native Caddy Instead of Docker on `e2-micro`?
On a `1 GB` RAM `e2-micro`, Docker Engine + containerd consume `~180–250 MB` RAM at idle. Running the statically compiled Go binary (`~21 MB` RSS) behind native Caddy (`~15 MB` RSS) leaves **>850 MB RAM free** for live WebSocket rooms and SQLite page cache, while still shipping a portable [Dockerfile](Dockerfile) for container environments.

---

## GCP Always Free Guardrails (Avoid Surprise Charges)

To stay **$0.00/month** on Google Cloud:

1. **Region:** Must be **`us-central1`**, **`us-west1`**, or **`us-east1`** (`us-central1-a` recommended).
2. **Boot Disk:** Must be **`pd-standard`** (<= **30 GB**). Do **not** accept the Console default (`pd-balanced`), which is billed.
3. **No External IPv4:** External IPv4 costs `~$0.005/hr` (`~$3.65/mo`) even on Always Free VMs. Use **External IPv6 (`$0.00/mo`)** behind Cloudflare Free Proxy so IPv4 and IPv6 browsers can both reach your API.
4. **Outbound Egress:** Always Free includes **1 GB/month** outbound egress from North America (excluding China/Australia). Configure a Cloudflare Cache Rule on `/media/*` so repeated image/PDF/video views are served from Cloudflare's edge instead of your VM.
5. **Budget Alert:** Create a **$1/month** GCP Billing Budget alert immediately after linking billing.

---

## Step 1: Prepare GCP Project, Dual-Stack Subnet & VM

Replace `<PROJECT_ID>`, `<BILLING_ACCOUNT_ID>`, and `<YOUR_DOMAIN>` with your actual values.

```bash
export GCP_PROJECT="quizzer-prod"         # globally unique project ID
export GCP_REGION="us-central1"
export GCP_ZONE="us-central1-a"
export GCP_VM="quizzer-vm"
export BACKUP_BUCKET="${GCP_PROJECT}-backups"

# 1. Create a dedicated project & link billing
gcloud projects create "${GCP_PROJECT}" --name="Quizzer Production"
gcloud billing projects link "${GCP_PROJECT}" --billing-account="<BILLING_ACCOUNT_ID>"

# 2. Enable required APIs
gcloud services enable compute.googleapis.com iap.googleapis.com storage.googleapis.com \
  --project="${GCP_PROJECT}"

# 3. Create a custom VPC + dual-stack IPv4/IPv6 subnet (required for External IPv6)
gcloud compute networks create quizzer-vpc \
  --project="${GCP_PROJECT}" \
  --subnet-mode=custom

gcloud compute networks subnets create quizzer-subnet-us \
  --project="${GCP_PROJECT}" \
  --network=quizzer-vpc \
  --region="${GCP_REGION}" \
  --range=10.10.0.0/24 \
  --stack-type=IPV4_IPV6 \
  --ipv6-access-type=EXTERNAL

# 4. Firewall rules: HTTPS (443) + HTTP (80) over IPv6, and SSH via IAP only (no public port 22)
gcloud compute firewall-rules create allow-quizzer-web-v6 \
  --project="${GCP_PROJECT}" \
  --network=quizzer-vpc \
  --direction=INGRESS \
  --action=ALLOW \
  --rules=tcp:80,tcp:443 \
  --source-ranges=::/0 \
  --target-tags=quizzer-web

gcloud compute firewall-rules create allow-quizzer-iap-ssh \
  --project="${GCP_PROJECT}" \
  --network=quizzer-vpc \
  --direction=INGRESS \
  --action=ALLOW \
  --rules=tcp:22 \
  --source-ranges=35.235.240.0/20 \
  --target-tags=quizzer-web

# 5. Create Always Free e2-micro VM (temporarily with ephemeral IPv4 for apt-get bootstrap)
gcloud compute instances create "${GCP_VM}" \
  --project="${GCP_PROJECT}" \
  --zone="${GCP_ZONE}" \
  --machine-type=e2-micro \
  --boot-disk-type=pd-standard \
  --boot-disk-size=30GB \
  --image-family=debian-12 \
  --image-project=debian-cloud \
  --network-interface="subnet=quizzer-subnet-us,stack-type=IPV4_IPV6,ipv6-network-tier=PREMIUM" \
  --tags=quizzer-web \
  --scopes=storage-rw
```

> **Note:** An ephemeral IPv4 is kept ONLY for the ~3-minute `apt-get` bootstrap below (costs `<$0.01`), then removed in Step 3 so ongoing cost is `$0.00/month`.

---

## Step 2: Bootstrap the VM (Swap, Caddy, Systemd, Data Dirs)

Connect via free IAP SSH:

```bash
gcloud compute ssh "${GCP_VM}" --project="${GCP_PROJECT}" --zone="${GCP_ZONE}" --tunnel-through-iap
```

Run on the VM:

```bash
set -euo pipefail

# 1. Create a 2 GB swapfile (prevents OOM kills on 1 GB RAM)
sudo fallocate -l 2G /swapfile
sudo chmod 600 /swapfile
sudo mkswap /swapfile
sudo swapon /swapfile
echo '/swapfile none swap sw 0 0' | sudo tee -a /etc/fstab
echo 'vm.swappiness=10' | sudo tee /etc/sysctl.d/99-quizzer-swap.conf
sudo sysctl -p /etc/sysctl.d/99-quizzer-swap.conf

# 2. Install Caddy (official repo) + sqlite3 for hot backups
sudo apt-get update
sudo apt-get install -y debian-keyring debian-archive-keyring apt-transport-https curl gnupg sqlite3
curl -1sLf 'https://dl.cloudsmith.io/public/caddy/stable/gpg.key' | sudo gpg --dearmor -o /usr/share/keyrings/caddy-stable-archive-keyring.gpg
curl -1sLf 'https://dl.cloudsmith.io/public/caddy/stable/debian.deb.txt' | sudo tee /etc/apt/sources.list.d/caddy-stable.list
sudo apt-get update
sudo apt-get install -y caddy

# 3. Create unprivileged quizzer user & runtime directories
sudo useradd --system --home /var/lib/quizzer --shell /usr/sbin/nologin quizzer
sudo mkdir -p /opt/quizzer /etc/quizzer /var/lib/quizzer/quiz_jsons /var/lib/quizzer/uploads /etc/caddy/certs
sudo chown -R quizzer:quizzer /opt/quizzer /var/lib/quizzer
sudo chown -R root:caddy /etc/caddy/certs
sudo chmod 0750 /etc/caddy/certs
```

---

## Step 3: Drop External IPv4 ($0/mo) & Get the VM's External IPv6

Run locally after `apt-get` completes on the VM:

```bash
# Drop the temporary External IPv4 access config so monthly IPv4 cost is $0.00
gcloud compute instances delete-access-config "${GCP_VM}" \
  --project="${GCP_PROJECT}" \
  --zone="${GCP_ZONE}" \
  --access-config-name="external-nat"

# Print the VM's External IPv6 address (use this in Cloudflare DNS AAAA record)
gcloud compute instances describe "${GCP_VM}" \
  --project="${GCP_PROJECT}" \
  --zone="${GCP_ZONE}" \
  --format='get(networkInterfaces[0].ipv6AccessConfigs[0].externalIpv6)'
```

> **Note:** Debian apt repositories, GCS (`storage.googleapis.com`), and Gmail SMTP (`smtp.gmail.com:587`) all support native IPv6. For backend deploys, `./deploy/deploy-to-gcp.sh` cross-compiles locally and pushes over IAP (`--tunnel-through-iap`), so the VM never needs to pull from `github.com`.

---

## Step 4: Configure Cloudflare Free DNS & Origin Certificate

1. **Add your domain to Cloudflare Free** and point your registrar's nameservers (e.g., GoDaddy) to the two nameservers Cloudflare assigns.
2. **DNS record:** In Cloudflare -> **DNS -> Records**, add:
   - Type: **`AAAA`**
   - Name: **`api`** (creates `api.yourdomain.com`)
   - IPv6 address: `<VM_EXTERNAL_IPV6_FROM_STEP_3>`
   - Proxy status: **Proxied (Orange Cloud)** (required so IPv4 browsers reach your IPv6-only VM!)
3. **SSL/TLS mode:** Set Cloudflare -> **SSL/TLS -> Overview** to **`Full (strict)`**.
4. **Origin Certificate:** Go to **SSL/TLS -> Origin Server -> Create Certificate** (15-year validity, RSA 2048, hostnames `*.yourdomain.com, yourdomain.com`). Save them onto the VM:
   - `/etc/caddy/certs/origin.pem` (`chmod 0644`, `chown root:caddy`)
   - `/etc/caddy/certs/origin.key` (`chmod 0640`, `chown root:caddy`)
5. **WebSockets:** Verify **Network -> WebSockets** is **ON** (enabled by default on Cloudflare Free).
6. **Edge Cache Rule (preserves GCP 1 GB/mo free egress):** Under **Caching -> Cache Rules -> Create Rule**:
   - Match: `URI Path` starts with `/media/`
   - Cache eligibility: **Eligible for cache**
   - Edge TTL: **Respect origin** (backend already returns `Cache-Control: public, max-age=86400`)

---

## Step 5: Install Service Configs & Deploy Backend Binary

Copy config templates to the VM via IAP:

```bash
gcloud compute scp --project="${GCP_PROJECT}" --zone="${GCP_ZONE}" --tunnel-through-iap \
  deploy/Caddyfile deploy/quizzer-backend.service deploy/backend.env.example deploy/backup-to-gcs.sh \
  "${GCP_VM}:/tmp/"
```

Install configs on the VM:

```bash
# Install systemd unit & production env file
sudo install -m 0644 /tmp/quizzer-backend.service /etc/systemd/system/quizzer-backend.service
sudo install -o root -g quizzer -m 0640 /tmp/backend.env.example /etc/quizzer/backend.env
sudo install -o root -g root -m 0755 /tmp/backup-to-gcs.sh /opt/quizzer/backup-to-gcs.sh

# Edit /etc/quizzer/backend.env with your real SECRET_KEY, ADMIN_KEY, CORS_ALLOWED_ORIGINS, SMTP
sudo nano /etc/quizzer/backend.env

# Install Caddyfile and pass API_DOMAIN via systemd drop-in
sudo install -m 0644 /tmp/Caddyfile /etc/caddy/Caddyfile
sudo mkdir -p /etc/systemd/system/caddy.service.d
printf '[Service]\nEnvironment=API_DOMAIN=api.yourdomain.com\n' | sudo tee /etc/systemd/system/caddy.service.d/override.conf

sudo systemctl daemon-reload
sudo systemctl enable quizzer-backend caddy
sudo systemctl restart caddy
```

From your local `backend/` directory, build and deploy the Go binary in one command:

```bash
GCP_PROJECT="${GCP_PROJECT}" GCP_ZONE="${GCP_ZONE}" GCP_VM="${GCP_VM}" ./deploy/deploy-to-gcp.sh
```

Verify externally over HTTPS:

```bash
curl -i https://api.yourdomain.com/health
# Expected: HTTP/2 200 {"driver":"sqlite","status":"healthy"}
```

---

## Step 6: Daily Automated Backups to Always Free GCS (5 GB Free)

Create a same-region (`us-central1`) Standard bucket with a 14-day auto-delete lifecycle rule:

```bash
gcloud storage buckets create "gs://${BACKUP_BUCKET}" \
  --project="${GCP_PROJECT}" \
  --location="${GCP_REGION}" \
  --default-storage-class=STANDARD \
  --uniform-bucket-level-access

cat <<'EOF' > /tmp/lifecycle.json
{
  "rule": [
    {
      "action": { "type": "Delete" },
      "condition": { "age": 14 }
    }
  ]
}
EOF
gcloud storage buckets update "gs://${BACKUP_BUCKET}" --lifecycle-file=/tmp/lifecycle.json
rm -f /tmp/lifecycle.json
```

Add a daily cron job on the VM (`sudo crontab -e`):

```cron
15 3 * * * GCS_BACKUP_BUCKET=quizzer-prod-backups /opt/quizzer/backup-to-gcs.sh >> /var/log/quizzer-backup.log 2>&1
```

---

## Step 7: Deploy Quizzer-Frontend on Vercel Free (Hobby)

1. Go to [vercel.com/new](https://vercel.com/new) and import **`Quizzer-Frontend`**.
2. Framework Preset: **Vite** (`npm run build`, output directory `dist`). `vercel.json` is already committed for SPA routing (`/(.*) -> /index.html`).
3. Under **Environment Variables**, configure:
   - `VITE_API_URL` = `https://api.yourdomain.com`
   - `VITE_WEBSOCKET_URL` = `wss://api.yourdomain.com` *(optional; derived automatically from `VITE_API_URL` if omitted)*
4. Add your custom domain (e.g. `yourdomain.com` / `www.yourdomain.com`) in Vercel -> **Settings -> Domains**, and create the matching DNS records in Cloudflare (**DNS Only / Grey Cloud** for Vercel domains so Vercel issues SSL directly).
5. Verify `CORS_ALLOWED_ORIGINS` in `/etc/quizzer/backend.env` includes your Vercel production domain and preview wildcard (e.g. `https://yourdomain.com,https://www.yourdomain.com,https://*.vercel.app`).

---

## Option 2 Fallback: No Custom Domain (`~$3.65/month`)

If you do not have an active custom domain yet:
1. Keep the VM's External IPv4 address (skip `delete-access-config` in Step 3; reserve a static IPv4 or use ephemeral IPv4 at `~$3.65/mo`).
2. Add an IPv4 firewall rule (`--source-ranges=0.0.0.0/0` for `tcp:80,tcp:443`).
3. Set `API_DOMAIN=api.<VM_IPV4_WITH_DASHES>.sslip.io` (e.g. `api.34-123-45-67.sslip.io`) and **comment out** the `tls /etc/caddy/certs/...` line in `/etc/caddy/Caddyfile` so Caddy automatically obtains a free Let's Encrypt certificate.
4. Set `VITE_API_URL=https://api.<VM_IPV4_WITH_DASHES>.sslip.io` in Vercel.

---

## Container Deployment (`Dockerfile`)

For Docker Compose, Cloud Run (with external MySQL/Turso), or any OCI container host:

```bash
docker build -t quizzer-backend:latest .
docker run -d --name quizzer-backend \
  -p 8080:8080 \
  -v quizzer_data:/data \
  --env-file .env \
  quizzer-backend:latest
```
