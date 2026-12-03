//go:build unit_test

package scalecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	bmhv1alpha1 "github.com/metal3-io/baremetal-operator/apis/metal3.io/v1alpha1"
	"github.com/rh-ecosystem-edge/eco-goinfra/pkg/clients"
	assistedv1beta1 "github.com/rh-ecosystem-edge/eco-goinfra/pkg/schemes/assisted/api/v1beta1"
	"github.com/rh-ecosystem-edge/eco-gotests/tests/system-tests/rdscore/internal/tsparams"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestWaitForBMHDeletedDistinguishesReadFailure(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := bmhv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}

	key := client.ObjectKey{Name: "worker", Namespace: "spoke"}
	if err := waitForBMHDeleted(fake.NewClientBuilder().WithScheme(scheme).Build(), key, time.Second); err != nil {
		t.Fatalf("confirmed NotFound should succeed: %v", err)
	}

	readFailure := errors.New("hub unreachable")
	apiClient := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return readFailure
		},
	}).Build()
	if err := waitForBMHDeleted(apiClient, key, time.Second); !errors.Is(err, readFailure) {
		t.Fatalf("read failure should not count as deletion, got %v", err)
	}
}

func TestAgentFallbackVerifiesCurrentIdentity(t *testing.T) {
	const worker, namespace = "worker", "spoke"
	scheme := runtime.NewScheme()
	if err := assistedv1beta1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	newAgent := func(name, host string) *assistedv1beta1.Agent {
		return &assistedv1beta1.Agent{ObjectMeta: metav1.ObjectMeta{
			Name: name, Namespace: namespace, UID: types.UID(name), ResourceVersion: "1",
			Labels: map[string]string{tsparams.AgentBMHLabel: host},
		}}
	}
	readFailure := errors.New("hub unreachable")
	for _, tc := range []struct {
		name                               string
		agents                             []client.Object
		listErr                            error
		wantTimeout, wantDelete, wantError bool
	}{
		{name: "one confirmed Agent", agents: []client.Object{newAgent("target", worker), newAgent("other", "another")},
			wantTimeout: true, wantDelete: true},
		{name: "ambiguous Agents", agents: []client.Object{newAgent("first", worker), newAgent("second", worker)}, wantError: true},
		{name: "failed read", listErr: readFailure, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			deletes := 0
			apiClient := &clients.Settings{Client: fake.NewClientBuilder().WithScheme(scheme).WithObjects(tc.agents...).
				WithInterceptorFuncs(interceptor.Funcs{
					List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
						if tc.listErr != nil {
							return tc.listErr
						}
						return c.List(ctx, list, opts...)
					},
					Delete: func(_ context.Context, _ client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
						deletes++
						preconditions := (&client.DeleteOptions{}).ApplyOptions(opts).Preconditions
						if obj.GetName() != "target" || preconditions == nil || preconditions.UID == nil ||
							*preconditions.UID != obj.GetUID() || preconditions.ResourceVersion == nil ||
							*preconditions.ResourceVersion != obj.GetResourceVersion() {
							t.Fatal("delete did not target the verified Agent and its resource version")
						}
						return nil
					},
				}).Build()}

			waitErr := WaitForAgentDeleted(apiClient, worker, namespace, 0)
			if errors.Is(waitErr, ErrAgentStillPresent) != tc.wantTimeout ||
				(tc.wantError && waitErr == nil) {
				t.Fatalf("unexpected waiter result: %v", waitErr)
			}
			if err := DeleteAgentByBMHLabel(apiClient, worker, namespace); (err != nil) != tc.wantError {
				t.Fatalf("unexpected fallback result: %v", err)
			}
			if (deletes == 1) != tc.wantDelete || deletes > 1 {
				t.Errorf("delete calls = %d; want one = %t", deletes, tc.wantDelete)
			}
		})
	}
}
