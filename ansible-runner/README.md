# GitOps Ansible runner

Argo CD owns this namespace, CronJob, webhook, RBAC and Secret references.
No workflow runs `kubectl` or changes cluster configuration. The webhook's
namespaced service account only creates execution Jobs from the GitOps-managed
CronJob template.

## Execution

The CronJob runs at 03:00 UTC on days 1, 6, 11, 16, 21, 26 and 31 where
present (`0 3 */5 * *`). Cron resets at each month boundary, so the gap to
the next month's first run can be shorter than five days. The schedule
ignores when the last run succeeded, missed windows are not replayed, and
webhook or manual runs do not reset it.

Jobs created manually from the CronJob in the Argo CD UI execute immediately.
The runner has no date guard, so every invocation applies configuration under
the same shared concurrency lock.

The Job's work `emptyDir` is mounted at both `/work` and `/home/runner`.
This keeps Ansible's environment-based home and the runner account's home
writable, including temporary files and binary caches for tasks delegated to
localhost. The container's root filesystem stays read-only, and managed nodes
keep their usual temporary paths.

Each execution clones `tpaulus/ansible`'s `main` branch and applies
`playbooks/site.yml` without `--limit`. The image ships with the Galaxy roles and
collections from that repository's `requirements.yml`. If the clone's file
matches the baked copy, the runner links the baked dependencies; otherwise it
installs them fresh. It also warns, then continues, when the image's Python
packages differ from the clone's `requirements.txt`. The NetBox production
inventory and playbook host scopes decide which hosts change. Network
provisioning, maintenance, migration and decommission playbooks stay out of
`site.yml`. The runner logs the resolved commit, and an unparseable or empty
inventory fails the run.

After checkout, each run creates a GitHub deployment for the resolved commit
in the `production` environment, then reports `in_progress`, `success` or
`failure`. Find its timestamp and status in the Ansible repository's
Deployments view. Success means the playbook completed; per-host results are in
the Job logs.
Failures can occur after some nodes have already changed. Checkout, credential
and lock failures happen before a deployment is created. If the pod is killed
or GitHub is unreachable while reporting the final status, a deployment may
remain in progress; inspect the Job logs. Reporting errors fail the Job, and
the runner does not apply the playbook if it cannot start reporting.

Both trigger paths acquire the same Kubernetes Lease with an atomic
resource-version update. A competing run fails immediately with a visible
error. Jobs have a four-hour total deadline and
no automatic retries; the Lease expires after five hours if a pod dies before
releasing it. Keep `activeDeadlineSeconds` at or below 14400 and the Lease
duration above that deadline plus termination grace. Do not shorten the Lease
while a run is active. Argo ignores runtime Lease state, including during sync.
The four-hour deadline also includes dependency installation and pending time.

Runs can modify the K3s cluster hosting the runner. Node reboots, upgrades or
network changes may interrupt it, so run cluster-wide disruptive maintenance
from an external controller. A successful webhook response only means a Job
was submitted. Check Job results and pod logs in Argo CD or the existing
observability stack. Completed Jobs expire after a day.

### Kured reboot protection

`AnsibleConfigurationInProgress` fires without a pending delay while any
`ansible` container in this namespace is running, covering scheduled and
webhook-created Jobs but not the idle webhook Deployment. Kured's existing
Prometheus blocker pauses reboots for this alert, so keep it out of Kured's
alert-name ignore expression. The first Alertmanager child route sends it
only to the `noop` receiver, with no email, Todoist or webhook notifications.
It resolves when no runner containers are running. Protection is subject to
kube-state-metrics scrape/evaluation latency and cannot cancel a reboot that
Kured has already started.

## Provisioning through GitOps

1. The image is built in `tpaulus/ansible` from `runner/` by
   `.github/workflows/runner-image.yml`. It uses that repository's
   `requirements.txt` and `requirements.yml`, so the image and the playbooks
   share one set of pins. On `main`, GitHub Actions publishes
   `ghcr.io/tpaulus/ansible-runner:gitops` and `sha-<commit>` for amd64 and
   arm64. Give `tpaulus/ansible` write access to the GHCR package under its
   Actions access settings. Make the package public, or provision an image-pull
   Secret through the secret manager and reference it in both pod
   specifications.
   Both pod specifications pin `gitops` by digest. Renovate opens and
   auto-merges digest updates here after a new image is published. Change image
   references in Git; do not restart workloads by hand or rely on a mutable tag
   refreshing an existing pod.
2. Use the shared SSH key from `K3S/Applier SSH Key` (field `private key`) as
   the read-only GitHub deploy key for `tpaulus/ansible` and authorize its public
   key on every production inventory node.
   The remote account needs the playbooks' privilege-escalation permissions:
   passwordless sudo, or existing vaulted `ansible_become_password` variables.
   The runner cannot answer an SSH passphrase prompt, so use an unencrypted
   key protected by the secret manager.
3. Create the following 1Password items. The existing operator creates the
   Secrets from the committed `OnePasswordItem` resources. Do not commit
   plaintext credentials or generated Secret YAML.
4. Merge/enable `argocd/applications/ansible-runner.yaml` once the image and
   credentials exist. Its parent application discovers it like the existing
   applications. Argo CD performs all reconciliation.

| 1Password item in `K3S` | Fields (exact names) |
| --- | --- |
| `Applier SSH Key` | `private key` (operator Secret key: `private-key`) |
| `Ansible-Runner` | `vault_password`, `NETBOX_TOKEN`, `ANSIBLE_REMOTE_USER`, `GITHUB_DEPLOYMENT_TOKEN` |
| `Ansible-Webhook` | `WEBHOOK_SECRET` (at least 32 random characters) |

The shared SSH key is projected as `/secrets/ssh_key` and copied with mode
0600 to `/work/.ssh/ssh_key` for both Git and Ansible.

`vault_password` is the existing Ansible Vault password stored in
`op://Infra/Ansible/password`, delivered as a read-only file, so the runner
needs no interactive 1Password login and keeps the repository's Vault identity.
The NetBox token should be read-only. The webhook pod does not mount runner
credentials, and its HMAC secret is not injected into Ansible Jobs.

Create `GITHUB_DEPLOYMENT_TOKEN` as a fine-grained personal access token limited
to `tpaulus/ansible` with Deployments read and write permission, or a classic
token with `repo_deployment` scope. The token owner must be able to create
deployments in that repository. Store it in the `Ansible-Runner` 1Password item
before syncing the CronJob, and rotate it before expiry. Only execution Jobs
mount it.

Supervise the first run. `site.yml` applies real changes to every inventory
host, including the existing appliance-protection checks. Nothing here performs
a live run or checks host readiness ahead of time.

### SSH trust

Node SSH uses OpenSSH's `StrictHostKeyChecking=accept-new`: unknown keys are
trusted on first use and recorded in `/work/.ssh/known_hosts` on the Job's
existing `emptyDir` volume, with no PVC or persistent host-key storage.
A run rejects a key that changes partway through, but every new Job starts with
an empty trust store and trusts the first key it sees again. You do not need to
collect node fingerprints ahead of time. TOFU assumes nobody intercepts the
first connection in each run.

For GitHub, `runner/github_known_hosts` in `tpaulus/ansible` holds the published
Ed25519, ECDSA and RSA keys from
[GitHub's SSH key documentation](https://docs.github.com/en/authentication/keeping-your-account-and-data-secure/githubs-ssh-key-fingerprints).
Git checks strictly against that file. If GitHub rotates its keys, update the
file there and let the image rebuild.

## Native GitHub webhook

In `tpaulus/ansible`, open Settings > Webhooks > Add webhook and configure:

| Setting | Value |
| --- | --- |
| Payload URL | `https://ansible-webhook.ing.k3s.brickyard.whitestar.systems/hooks/ansible` |
| Content type | `application/json` |
| Secret | The `WEBHOOK_SECRET` value from `K3S/Ansible-Webhook` |
| SSL verification | Enabled |
| Events | Just the push event |
| Active | Enabled |

The endpoint uses ordinary HTTPS on port 443, with an explicit
`NoClientCert` TLS option on both `websecure` and `web-mtls`. The public
`traefik-mtls` LoadBalancer maps port 443 to `web-mtls`, so the Ingress must
include that entrypoint even though this webhook does not require mTLS.
GitHub Actions needs no mTLS certificates, SSH keys or trigger workflow.
GitHub must be able to resolve and reach the endpoint publicly. Other ingress routes keep their existing client-certificate policy.

`adnanh/webhook` verifies GitHub's `X-Hub-Signature-256` HMAC, repository and
event. Signed setup pings are acknowledged without submitting a Job. Only
non-deletion pushes to `tpaulus/ansible`'s `main` branch submit Jobs. Request
fields cannot select a repository, playbook, command, image or arbitrary Git
revision. Job names use the signed push payload's commit SHA to deduplicate
redeliveries while the Job exists. GitHub does not sign a delivery timestamp,
so the receiver has no timestamp window, and an old signed payload can be
replayed after the completed Job expires. The Job applies the latest `main`,
which may be newer than the triggering SHA. Push hooks do not wait for Actions
lint checks to finish.

After rotating the shared HMAC secret, update the repository webhook and the
1Password item, then change the Deployment pod template in Git to reload its
environment.

## Image publishing and validation

The image, its build workflow and its Python and Galaxy pins live in
`tpaulus/ansible`; see the "Runner image" section of that repository's README.
The workflow pushes to GHCR with `GITHUB_TOKEN`, tags and labels the image with
Docker metadata, builds for amd64 and arm64, and attests the published digest.
Image builds run `ansible`, `ansible-galaxy` and `ansible-playbook` with
`--version` before publishing.

Use the existing manifest/schema, YAML and workflow linters for configuration
validation. Check alert rules and Alertmanager configuration with
`promtool check rules` and `amtool check-config`. SSH, NetBox, Vault, GitHub
deployment permissions and external webhook reachability can only be checked
on a live deployment once credentials exist.

If inventory loading fails with `'netbox-version'`, check the preceding
output for `Permission denied` on `/api/status/`. The pinned NetBox inventory
plugin substitutes an empty result for HTTP 403, then fails when reading the
version. Check the `NETBOX_TOKEN` in `K3S/Ansible-Runner`, its enabled/expiry
and allowed-IP settings, and whether a proxy is denying the request. An
in-cluster runner may use a different source IP from a workstation. Do not
disable certificate verification or grant superuser access to work around it.
The runner prints captured command output on failure, so these messages appear
above the subprocess traceback.
