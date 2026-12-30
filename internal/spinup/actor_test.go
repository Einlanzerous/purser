package spinup

import (
	"context"
	"testing"

	"github.com/Einlanzerous/purser/internal/model"
)

// A run that would write rows with nobody named on them is refused before any
// upstream call (SERV-551).
func TestApply_NeedsAnActor(t *testing.T) {
	var calls []model.ResourceKind
	svc := newTestService(newStore(), NewRegistry(allKinds(&calls)...))
	if _, err := svc.Ensure(context.Background(), Request{Spec: directSpec(), Apply: true}); err == nil {
		t.Error("Ensure applied")
	}
	if _, err := svc.Teardown(context.Background(), TeardownRequest{ServiceKey: "interlock", Hostname: teardownHost, Apply: true}); err == nil {
		t.Error("Teardown applied")
	}
	if len(calls) != 0 {
		t.Errorf("upstream was called: %v", calls)
	}
}
