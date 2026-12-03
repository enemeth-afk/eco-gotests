//go:build unit_test

package gitops

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	argocdtypes "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/argocd/argocdtypes/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestRollbackRequiresLastPushedTip(t *testing.T) {
	if _, err := exec.LookPath("git-receive-pack"); err != nil {
		t.Skip("local Git transport requires git-receive-pack")
	}

	for _, competingWriter := range []bool{false, true} {
		t.Run(fmt.Sprintf("competing writer=%t", competingWriter), func(t *testing.T) {
			root := t.TempDir()
			remotePath := filepath.Join(root, "remote.git")
			remote, err := git.PlainInit(remotePath, true)
			if err != nil {
				t.Fatal(err)
			}
			seedDir := filepath.Join(root, "seed")
			seed, err := git.PlainInit(seedDir, false)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := seed.CreateRemote(&config.RemoteConfig{Name: remoteName, URLs: []string{remotePath}}); err != nil {
				t.Fatal(err)
			}

			identity := &object.Signature{Name: "test", Email: "test@example.test", When: time.Now()}
			baseline := pushTestFile(t, &SiteRepo{Repository: seed, Dir: seedDir, branch: "master", identity: identity}, "baseline")
			clone := func(name string) *SiteRepo {
				dir := filepath.Join(root, name)
				repo, err := git.PlainClone(dir, false, &git.CloneOptions{URL: remotePath})
				if err != nil {
					t.Fatal(err)
				}

				return &SiteRepo{Repository: repo, Dir: dir, branch: "master", identity: identity}
			}
			scenario := clone("scenario")
			if scenario.HasPushed() || scenario.Rollback(baseline) == nil {
				t.Fatal("rollback was armed before any push")
			}
			pushTestFile(t, scenario, "scenario update")
			pushTestFile(t, scenario, "second scenario update")

			wantTip := baseline
			if competingWriter {
				wantTip = pushTestFile(t, clone("other-writer"), "unrelated update")
			}
			err = scenario.Rollback(baseline)
			if (err != nil) != competingWriter {
				t.Fatalf("rollback error = %v, competing writer = %t", err, competingWriter)
			}
			tip, err := remote.Reference(plumbing.Master, true)
			if err != nil || tip.Hash().String() != wantTip {
				t.Fatalf("remote tip = %v, %v; want %s", tip, err, wantTip)
			}
		})
	}
}

func pushTestFile(t *testing.T, repo *SiteRepo, value string) string {
	t.Helper()
	if err := repo.WriteFile("site.yaml", value); err != nil {
		t.Fatal(err)
	}
	sha, err := repo.CommitAndPush(value, "site.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return sha
}

func TestSyncRequiresResultAtRequestedRevision(t *testing.T) {
	app := testApplication()
	scheme := runtime.NewScheme()
	if err := argocdtypes.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	key := client.ObjectKeyFromObject(app)
	patched := false
	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(app).
		WithStatusSubresource(app).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
			opts ...client.PatchOption) error {
			patched = true
			if err := c.Patch(ctx, obj, patch, opts...); err != nil {
				return err
			}

			live := &argocdtypes.Application{}
			if err := c.Get(ctx, key, live); err != nil {
				return err
			}
			if live.Operation == nil || live.Operation.Sync == nil || live.Operation.Sync.Revision != "target" {
				return fmt.Errorf("one-shot sync targets the wrong revision: %+v", live.Operation)
			}
			if live.Spec.SyncPolicy == nil || len(live.Spec.SyncPolicy.SyncOptions) != 1 ||
				live.Spec.SyncPolicy.SyncOptions[0] != "CreateNamespace=true" || live.Spec.SyncPolicy.Automated != nil {
				return fmt.Errorf("one-shot sync changed the Application's sync policy")
			}

			live.Operation = nil
			if err := c.Update(ctx, live); err != nil {
				return err
			}
			live.Status.OperationState.SyncResult.Revision = "target"

			return c.Status().Update(ctx, live)
		},
	}).Build()

	if err := waitForRevisionSynced(apiClient, key, "target", time.Second, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if !patched {
		t.Fatal("stale successful operation was accepted without requesting a sync")
	}
}

func TestSyncDoesNotOverwriteConcurrentOperation(t *testing.T) {
	app := testApplication()
	scheme := runtime.NewScheme()
	if err := argocdtypes.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	key := client.ObjectKeyFromObject(app)
	patches := 0
	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithObjects(app).
		WithInterceptorFuncs(interceptor.Funcs{
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
				opts ...client.PatchOption) error {
				patches++
				live := &argocdtypes.Application{}
				if err := c.Get(ctx, key, live); err != nil {
					return err
				}
				live.Operation = &argocdtypes.Operation{Sync: &argocdtypes.SyncOperation{Revision: "another-writer"}}
				if err := c.Update(ctx, live); err != nil {
					return err
				}

				return c.Patch(ctx, obj, patch, opts...)
			},
		}).Build()

	if err := waitForRevisionSynced(apiClient, key, "target", 100*time.Millisecond, time.Millisecond); err == nil {
		t.Fatal("expected a timeout while the competing operation remains queued")
	}
	if err := apiClient.Get(context.Background(), key, app); err != nil {
		t.Fatal(err)
	}
	if patches != 1 || app.Operation == nil || app.Operation.Sync.Revision != "another-writer" {
		t.Fatalf("competing operation was not preserved: patches=%d, operation=%+v", patches, app.Operation)
	}
}

func testApplication() *argocdtypes.Application {
	return &argocdtypes.Application{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-app", Namespace: "gitops"},
		Spec: argocdtypes.ApplicationSpec{
			SyncPolicy: &argocdtypes.SyncPolicy{SyncOptions: argocdtypes.SyncOptions{"CreateNamespace=true"}},
		},
		Status: argocdtypes.ApplicationStatus{
			Sync: argocdtypes.SyncStatus{Revision: "target", Status: "Synced"},
			OperationState: &argocdtypes.OperationState{
				Phase:      "Succeeded",
				SyncResult: &argocdtypes.SyncOperationResult{Revision: "old"},
			},
		},
	}
}
