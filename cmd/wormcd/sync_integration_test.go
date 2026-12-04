package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/containerd/errdefs"
	"github.com/d00p1/wormcd/internal/api"
	"github.com/d00p1/wormcd/internal/cluster"
	"github.com/d00p1/wormcd/internal/desired"
	"github.com/d00p1/wormcd/internal/manifest"
	"github.com/d00p1/wormcd/internal/reconcile"
	"github.com/d00p1/wormcd/internal/runtime"
	"github.com/d00p1/wormcd/internal/runtime/swarm"
	"github.com/d00p1/wormcd/internal/store"
	swarmtypes "github.com/moby/moby/api/types/swarm"
	"github.com/moby/moby/client"
)

// TestIntegrationSync is the end-to-end M1 stand: on a real Swarm manager it
// runs sync, status, history and rollback against a disposable target and
// covers creation, a spec change, manual drift, a failing image and rollback
// as the recovery. Enable it with WORMCD_INTEGRATION=1.
func TestIntegrationSync(t *testing.T) {
	if os.Getenv("WORMCD_INTEGRATION") == "" {
		t.Skip("set WORMCD_INTEGRATION=1 to run against a Docker daemon")
	}

	cfg := diffIntegrationConfig()
	docker, err := cluster.New(cfg)
	if err != nil {
		t.Fatalf("cluster.New: %v", err)
	}
	t.Cleanup(func() {
		if err := docker.Close(); err != nil {
			t.Errorf("Close: %v", err)
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()

	info, err := docker.Info(ctx, client.InfoOptions{})
	if err != nil {
		t.Fatalf("Info: %v", err)
	}
	if !info.Info.Swarm.ControlAvailable {
		t.Skip("Docker daemon is not a Swarm manager")
	}

	const (
		firstImage   = "nginx@sha256:a8b39bd9cf0f83869a2162827a0caf6137ddf759d50a171451b335cecc87d236"
		secondImage  = "nginx@sha256:5616878291a2eed594aee8db4dade5878cf7edcb475e59193904b198d9b830de"
		missingImage = "nginx:0.0.0-missing"
	)
	app := fmt.Sprintf("it%x", time.Now().UnixNano())
	target := "staging"
	ref := app + "/" + target
	root := t.TempDir()
	data := filepath.Join(t.TempDir(), "wormcd.db")

	writeSyncStand(t, root, app, target)
	writeSyncOverlay(t, root, target, firstImage, 1, true)
	state, err := manifest.Load(ctx, manifest.Options{App: ref, Root: root})
	if err != nil {
		t.Fatalf("load stand: %v", err)
	}
	web := state.Namespace + "_web"
	extra := state.Namespace + "_extra"

	// Secrets are external in v0: the operator creates it by hand, as the
	// runbook says; WormCD only references it.
	secret, err := docker.SecretCreate(ctx, client.SecretCreateOptions{
		Spec: swarmtypes.SecretSpec{
			Annotations: swarmtypes.Annotations{Name: state.Secrets[0].Name},
			Data:        []byte("stand-secret"),
		},
	})
	if err != nil {
		t.Fatalf("create secret: %v", err)
	}
	cleanupSyncObject(t, state.Secrets[0].Name, func(ctx context.Context) error {
		_, err := docker.SecretRemove(ctx, secret.ID, client.SecretRemoveOptions{})
		return err
	})
	network, err := docker.NetworkCreate(ctx, app+"_shared", client.NetworkCreateOptions{Driver: "overlay"})
	if err != nil {
		t.Fatalf("create external network: %v", err)
	}
	cleanupSyncObject(t, app+"_shared", func(ctx context.Context) error {
		_, err := docker.NetworkRemove(ctx, network.ID, client.NetworkRemoveOptions{})
		return err
	})
	cleanupSyncStand(t, docker, state)

	provide := func() (reconcile.RuntimeFactory, func()) {
		return func(context.Context, string) (runtime.Runtime, error) {
			return swarm.New(docker), nil
		}, func() {}
	}

	// 1. A first sync creates every object and records revision 1.
	revision := syncRevision(t, ref, root, data, provide)
	if revision != 1 {
		t.Fatalf("first sync revision = %d, want 1", revision)
	}
	requireLiveStatus(t, ref, root, data, provide, store.StatusSynced)
	requireServiceReplicas(t, ctx, docker, web, 1)
	requireServiceImage(t, ctx, docker, web, firstImage)
	requireServiceReplicas(t, ctx, docker, extra, 0)

	// 2. Apply a new digest and prune the removed service in revision 2.
	writeSyncOverlay(t, root, target, secondImage, 2, false)
	revision = syncRevision(t, ref, root, data, provide)
	if revision != 2 {
		t.Fatalf("second sync revision = %d, want 2", revision)
	}
	requireServiceReplicas(t, ctx, docker, web, 2)
	requireServiceImage(t, ctx, docker, web, secondImage)
	if _, err := docker.ServiceInspect(ctx, extra, client.ServiceInspectOptions{}); !errdefs.IsNotFound(err) {
		t.Fatalf("inspect pruned service %s: got %v, want not found", extra, err)
	}

	// 3. Manual drift is reported and healed by the next sync.
	driftService(t, ctx, docker, web)
	requireLiveStatus(t, ref, root, data, provide, store.StatusOutOfSync)
	revision = syncRevision(t, ref, root, data, provide)
	if revision != 3 {
		t.Fatalf("healing sync revision = %d, want 3", revision)
	}
	requireServiceEnv(t, ctx, docker, web, "WORMCD_DRIFT=1", false)

	// 4. An image that cannot run fails the sync: the target is Degraded,
	// keeps its message and its last successful revision.
	writeSyncOverlay(t, root, target, missingImage, 2, false)
	_, err = syncRun(t, ref, root, data, provide)
	var runErr *reconcile.RunError
	if !errors.As(err, &runErr) || runErr.Stage != "apply" || errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sync with a missing image: got %v, want an apply failure without a timeout", err)
	}
	status := statusView(t, ref, root, data, provide)
	if status.Target.Status != store.StatusDegraded {
		t.Fatalf("stored status = %s, want Degraded", status.Target.Status)
	}
	if status.Target.Message == "" {
		t.Fatal("Degraded target has no message")
	}
	if status.Target.LastRevision != 3 {
		t.Fatalf("last revision = %d, want 3", status.Target.LastRevision)
	}
	requireHistoryLen(t, ref, data, provide, 3)

	// 5. Rollback restores a stored spec even while the checkout still
	// declares the bad image. Aligning the checkout then clears live drift.
	rolled := rollbackRevision(t, ref, root, data, provide, 1)
	if rolled != 4 {
		t.Fatalf("rollback revision = %d, want 4", rolled)
	}
	requireServiceImage(t, ctx, docker, web, firstImage)
	requireServiceReplicas(t, ctx, docker, web, 1)
	requireServiceReplicas(t, ctx, docker, extra, 0)
	requireServiceEnv(t, ctx, docker, web, "WORMCD_DRIFT=1", false)
	requireLiveStatus(t, ref, root, data, provide, store.StatusOutOfSync)
	writeSyncOverlay(t, root, target, firstImage, 1, true)
	requireLiveStatus(t, ref, root, data, provide, store.StatusSynced)
	requireHistoryLen(t, ref, data, provide, 4)
}

// writeSyncStand writes a minimal deploy repository: one web service on an
// inline config, an external secret and a volume. Its overlay controls the
// image and replica count; the secret name is unique to the test run.
func writeSyncStand(t *testing.T, root, app, target string) {
	t.Helper()

	appDir := filepath.Join(root, "apps", "web")
	if err := os.MkdirAll(filepath.Join(appDir, "envs"), 0o755); err != nil {
		t.Fatalf("create app dir: %v", err)
	}

	compose := fmt.Sprintf(`services:
  web:
    image: nginx:alpine
    configs:
      - source: app
        target: /etc/wormcd/config
    secrets:
      - source: tls
        target: /run/secrets/tls
    volumes:
      - data:/data
    networks:
      - default
      - shared

networks:
  default: {}
  shared:
    external: true
    name: %s_shared

configs:
  app:
    content: |
      stand

secrets:
  tls:
    external: true
    name: %s_tls

volumes:
  data: {}
`, app, app)
	if err := os.WriteFile(filepath.Join(appDir, "compose.yaml"), []byte(compose), 0o644); err != nil {
		t.Fatalf("write compose: %v", err)
	}

	application := fmt.Sprintf(`apiVersion: wormcd.dev/v1alpha1
kind: Application
metadata:
  name: %s
spec:
  compose: compose.yaml
  targets:
    - name: %s
      cluster: local
      overlay: envs/%s.compose.yaml
`, app, target, target)
	if err := os.WriteFile(filepath.Join(appDir, "wormcd.yaml"), []byte(application), 0o644); err != nil {
		t.Fatalf("write manifest: %v", err)
	}
}

func writeSyncOverlay(t *testing.T, root, target, image string, replicas int, withExtra bool) {
	t.Helper()

	path := filepath.Join(root, "apps", "web", "envs", target+".compose.yaml")
	overlay := fmt.Sprintf(`services:
  web:
    image: %s
    deploy:
      replicas: %d
`, image, replicas)
	if withExtra {
		overlay += fmt.Sprintf(`  extra:
    image: %s
    deploy:
      replicas: 0
`, image)
	}
	if err := os.WriteFile(path, []byte(overlay), 0o644); err != nil {
		t.Fatalf("write staging overlay: %v", err)
	}
}

func syncRun(t *testing.T, ref, root, data string, provide runtimeProvider) (string, error) {
	t.Helper()

	var out bytes.Buffer
	err := runSyncWith([]string{ref, "--root", root, "--data", data, "--output", "json"}, &out, provide)
	return out.String(), err
}

// syncRevision runs sync and returns the recorded revision.
func syncRevision(t *testing.T, ref, root, data string, provide runtimeProvider) int64 {
	t.Helper()

	out, err := syncRun(t, ref, root, data, provide)
	if err != nil {
		t.Fatalf("sync %s: %v", ref, err)
	}
	var view api.RunView
	if err := json.Unmarshal([]byte(out), &view); err != nil {
		t.Fatalf("decode sync result %q: %v", out, err)
	}
	return view.Revision
}

func rollbackRevision(t *testing.T, ref, root, data string, provide runtimeProvider, to int64) int64 {
	t.Helper()

	var out bytes.Buffer
	args := []string{ref, "--revision", fmt.Sprint(to), "--root", root, "--data", data, "--output", "json"}
	if err := runRollbackWith(args, &out, provide); err != nil {
		t.Fatalf("rollback %s to %d: %v", ref, to, err)
	}
	var view api.RunView
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("decode rollback result %q: %v", out.String(), err)
	}
	return view.Revision
}

func statusView(t *testing.T, ref, root, data string, provide runtimeProvider) api.StatusView {
	t.Helper()

	var out bytes.Buffer
	args := []string{ref, "--root", root, "--data", data, "--output", "json"}
	if err := runStatusWith(args, &out, provide); err != nil {
		t.Fatalf("status %s: %v", ref, err)
	}
	var view api.StatusView
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("decode status %q: %v", out.String(), err)
	}
	return view
}

func requireLiveStatus(t *testing.T, ref, root, data string, provide runtimeProvider, want store.Status) {
	t.Helper()

	status := statusView(t, ref, root, data, provide)
	if status.Live != want {
		t.Fatalf("live status = %s, want %s (target: %s %s)",
			status.Live, want, status.Target.Status, status.Target.Message)
	}
}

func requireHistoryLen(t *testing.T, ref, data string, provide runtimeProvider, want int) {
	t.Helper()

	var out bytes.Buffer
	args := []string{ref, "--data", data, "--output", "json"}
	if err := runHistoryWith(args, &out, provide); err != nil {
		t.Fatalf("history %s: %v", ref, err)
	}
	var view api.HistoryView
	if err := json.Unmarshal(out.Bytes(), &view); err != nil {
		t.Fatalf("decode history %q: %v", out.String(), err)
	}
	if len(view.Revisions) != want {
		t.Fatalf("history has %d revisions, want %d: %s", len(view.Revisions), want, out.String())
	}
}

// driftService adds an environment variable to the service, as a manual
// change outside WormCD would.
func driftService(t *testing.T, ctx context.Context, api *client.Client, name string) {
	t.Helper()

	inspected, err := api.ServiceInspect(ctx, name, client.ServiceInspectOptions{})
	if err != nil {
		t.Fatalf("inspect service: %v", err)
	}
	spec := inspected.Service.Spec
	spec.TaskTemplate.ContainerSpec.Env = append(spec.TaskTemplate.ContainerSpec.Env, "WORMCD_DRIFT=1")
	if _, err := api.ServiceUpdate(ctx, inspected.Service.ID, client.ServiceUpdateOptions{
		Version: inspected.Service.Version,
		Spec:    spec,
	}); err != nil {
		t.Fatalf("drift service: %v", err)
	}
}

func requireServiceReplicas(t *testing.T, ctx context.Context, api *client.Client, name string, want uint64) {
	t.Helper()

	inspected, err := api.ServiceInspect(ctx, name, client.ServiceInspectOptions{})
	if err != nil {
		t.Fatalf("inspect service %s: %v", name, err)
	}
	replicas := inspected.Service.Spec.Mode.Replicated.Replicas
	if replicas == nil || *replicas != want {
		t.Fatalf("service %s replicas = %v, want %d", name, replicas, want)
	}
}

func requireServiceImage(t *testing.T, ctx context.Context, api *client.Client, name, want string) {
	t.Helper()

	inspected, err := api.ServiceInspect(ctx, name, client.ServiceInspectOptions{})
	if err != nil {
		t.Fatalf("inspect service %s: %v", name, err)
	}
	if got := inspected.Service.Spec.TaskTemplate.ContainerSpec.Image; got != want {
		t.Fatalf("service %s image = %q, want %q", name, got, want)
	}
}

func requireServiceEnv(t *testing.T, ctx context.Context, api *client.Client, name, env string, want bool) {
	t.Helper()

	inspected, err := api.ServiceInspect(ctx, name, client.ServiceInspectOptions{})
	if err != nil {
		t.Fatalf("inspect service %s: %v", name, err)
	}
	found := false
	for _, e := range inspected.Service.Spec.TaskTemplate.ContainerSpec.Env {
		if e == env {
			found = true
		}
	}
	if found != want {
		t.Fatalf("service %s env %q present = %v, want %v", name, env, found, want)
	}
}

// Swarm can delete the service before it has shut down the tasks and freed
// their mounts and network attachments. Retry removal, not service inspection.
func cleanupSyncObject(t *testing.T, name string, remove func(context.Context) error) {
	t.Helper()

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		for {
			err := remove(ctx)
			if err == nil || errdefs.IsNotFound(err) {
				return
			}
			select {
			case <-ctx.Done():
				t.Errorf("remove %s: %v", name, err)
				return
			case <-time.After(time.Second):
			}
		}
	})
}

// cleanupSyncStand removes the labelled objects a sync created. Cleanups run
// LIFO, so it registers them bottom-up: the service goes first, the volume
// last.
func cleanupSyncStand(t *testing.T, api *client.Client, state *desired.Desired) {
	t.Helper()

	for _, v := range state.Volumes {
		name := v.Name
		cleanupSyncObject(t, name, func(ctx context.Context) error {
			_, err := api.VolumeRemove(ctx, name, client.VolumeRemoveOptions{Force: true})
			return err
		})
	}
	for _, n := range state.Networks {
		if n.External {
			continue
		}
		name := n.Name
		cleanupSyncObject(t, name, func(ctx context.Context) error {
			_, err := api.NetworkRemove(ctx, name, client.NetworkRemoveOptions{})
			return err
		})
	}
	for _, c := range state.Configs {
		name := c.Name
		cleanupSyncObject(t, name, func(ctx context.Context) error {
			_, err := api.ConfigRemove(ctx, name, client.ConfigRemoveOptions{})
			return err
		})
	}
	for _, s := range state.Services {
		name := s.Name
		cleanupSyncObject(t, name, func(ctx context.Context) error {
			_, err := api.ServiceRemove(ctx, name, client.ServiceRemoveOptions{})
			return err
		})
	}
}
