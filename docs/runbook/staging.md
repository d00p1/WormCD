# M1 staging rehearsal

Run this before a release on the staging Swarm manager, using a local copy of
[`examples/deploy-repo`](../../examples/deploy-repo/). Test `web/staging`, not
`web/prod`. Use a disposable Swarm or an isolated staging target: this
rehearsal removes services and deliberately deploys a bad image.

## Prepare

- Point the Docker CLI at the local Swarm manager that WormCD uses at
  `/var/run/docker.sock`. Check that the example's ingress port `8080` is
  free, or change the published port in the scratch copy.
- The example image must be pullable by the Swarm nodes. Pick two known-good
  digests of `ghcr.io/d00p1/wormcd-demo` for the rollout and rollback. The
  example's placement rule requires a worker; on a single manager remove the
  `node.role == worker` constraint in the scratch copy.
- Create the external secret before syncing. The example uses
  `staging_tls_key`. Read the value from a file outside the checkout; never
  commit it. The example's default overlay network is managed by WormCD.
  If the manifest also declares a network as `external: true`, create that
  overlay network separately under the exact declared name, without WormCD
  ownership labels. WormCD does not clean up external resources.

```sh
mise x -- make build
root="$(mktemp -d)"
cp -R examples/deploy-repo/. "$root/"
data="$root/wormcd.db"
docker secret create staging_tls_key /path/to/staging-tls.key
# Only for an external network declared in the manifest:
# docker network create --driver overlay NETWORK_NAME
```

In the scratch copy, edit `apps/web/envs/staging.compose.yaml` for the steps
below. Set `services.web.image` to the full `repo@sha256:...` reference. Set
`services.web.deploy.replicas` to `1` for the first sync on a small Swarm.
Use a fresh database and the same checkout for every command.

```sh
./bin/wormcd diff --app web/staging --root "$root"   # exit 2: changes planned
./bin/wormcd sync web/staging --root "$root" --data "$data"
./bin/wormcd status web/staging --root "$root" --data "$data"
./bin/wormcd history web/staging --data "$data"
docker service ps --no-trunc wormcd_web_staging_web
```

## Verify the rollout and recovery

1. **Create.** The first sync records revision 1. Check that the service is
   running the first digest and both stored and live status are `Synced`.
2. **Update.** Change only the image reference in the staging overlay to the
   second digest and sync again. Check revision 2 and the new digest in
   `docker service inspect wormcd_web_staging_web`.
3. **Heal drift.** Run
   `docker service update --env-add WORMCD_DRIFT=1 wormcd_web_staging_web`
   and wait for that update to finish. Live status should be `OutOfSync`.
   Sync again: revision 3 should be `Synced`, without the added variable.
4. **Fail.** Set the overlay image to a valid reference that does not exist,
   such as `nginx:0.0.0-missing`, and sync. Expect a nonzero exit, a
   `Degraded` stored status with a message, and revision 3 still last in
   history. Use `docker service ps --no-trunc wormcd_web_staging_web` for task
   errors if the update does not report the cause.
5. **Roll back.** Leave the bad image in the checkout for this command:

   ```sh
   ./bin/wormcd rollback web/staging --revision 1 --root "$root" --data "$data"
   ```

   Rollback restores the first digest as revision 4 without editing the
   checkout. Stored status should be `Synced`, while live status stays
   `OutOfSync` until you put the first digest back in the overlay. Verify that
   history keeps revisions 1–4 and that the failed sync added no revision.
6. **Prune.** To exercise removal while keeping `web`, add a second service
   to `services` in the staging overlay using the first digest and
   `deploy.replicas: 0`. Sync and verify its service exists. Remove the entry
   from the overlay and sync again; only the second service should disappear.

After the rehearsal, remove the services owned by the disposable target and
wait for their tasks to exit before removing their configs, network and
volume. Remove only external secrets and networks created for this run and
only after they are no longer in use.

## Automated coverage

The CI integration job runs `TestIntegrationSync` on a single-node Swarm.
It uses two public nginx digests, its own SQLite database, and a uniquely
named target. To run it against a local Swarm manager:

```sh
WORMCD_INTEGRATION=1 mise x -- go test ./cmd/wormcd -run '^TestIntegrationSync$' -count=1 -v
mise run check
```

The automated run does not replace the staging rehearsal with the actual
release image and placement settings.
