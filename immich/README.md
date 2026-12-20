# Immich

Immich stores its photo and video library on the TrueNAS NFS share
`woodlandpark.brickyard.whitestar.systems:/mnt/tank/Photos`. The PV advertises
1 Ti for Kubernetes binding; NFS does not enforce that as a quota.
The Immich server runs as UID/GID 3000 to match the share's ownership.

Before syncing the application, create the 1Password item at
`vaults/K3S/items/immich-db` with `username`, `password`, and `database` fields.
Use `immich` for the database name. The OnePassword operator publishes that
item as the `immich-db` Secret in the `immich` namespace.

The API and microservices run separately. The microservices HPA targets 75% of
the 2 CPU request, scales between one and two replicas, and waits 10 minutes
before scaling down. Pods request 16 GiB of memory without a memory limit and
prefer different nodes. These are initial settings: the previous combined
server peaked at about 33 GiB, so review worker memory and node capacity after
the split before increasing the replica count. CPU utilization may not reflect
jobs waiting on other services.
