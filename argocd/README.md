# Argo CD

Use `argocd login argocd.it.paulus.family --grpc-web` for CLI access through
the Kubernetes Ingress.

## Consolidated applications

Traefik, Loki, Longhorn, MetalLB, cert-manager, Kured, and Databasus combine
their Helm charts with their related configuration and components.

Before syncing the consolidation, verify that the `traefik-customizations`,
`loki-nas`, `loki-rules`, `promtail`, `longhorn-deps`, `metallb-config`,
`cert-manager-deps`, `cert-manager-webhook-bunny`, `kured-alert-silencer`,
and `databasus-agent` Applications have no resource-deletion finalizers.
The parent application prunes these Applications; a resource-deletion
finalizer would also delete their workloads instead of leaving them for the
consolidated Applications to adopt. After syncing, check that the consolidated
Applications are synced and healthy and that their resources are no longer
reported as shared.

## GitHub webhooks

The GitHub webhook endpoint is exposed at
`https://argocd-webhook.ing.k3s.brickyard.whitestar.systems/api/webhook` on
Traefik's `web-mtls` listener. The route uses a dedicated TLS option without
client authentication, while the rest of `web-mtls` continues to require
mTLS. It is limited to GitHub's `hooks` CIDR list by the
`github-webhook-ip-allowlist` middleware.

Argo CD now runs a one-off `github-webhook-ip-sync-postsync` hook after
deployments. That hook creates an immediate Job from the
`github-webhook-ip-sync` CronJob, which remains the single source of truth for
the actual sync behavior and continues refreshing the allowlist every six
hours. The sync job fetches `https://api.github.com/meta` and only replaces
the middleware when the response contains a non-empty `hooks` list; a failed
or malformed fetch leaves the last known-good list in place. GitHub documents
this endpoint as the source for webhook IP ranges, so the sync jobs should be
monitored for failures. The sync pod uses explicit public resolvers and talks
to the Kubernetes API via the in-cluster service environment variables, so it
does not depend on cluster DNS for either step. The initial middleware list is
intentionally deny-all until the first successful sync.

Add a `webhook.github.secret` field to the existing OnePassword item
`vaults/K3S/items/argocd`. The OnePassword operator then exposes it through
the existing `argocd-secret`, which Argo CD uses to validate GitHub webhook
signatures. Configure the GitHub webhook with the same value, HTTPS, and only
the required events.
