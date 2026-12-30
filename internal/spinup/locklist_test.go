package spinup

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/Einlanzerous/purser/internal/model"
)

var notSelf = []AccessShape{AccessGated, AccessBookmark, AccessNone}

func TestLockList_UnusableAllowsOnlySelf(t *testing.T) {
	for name, raw := range map[string]string{
		"unset":          "",
		"blank":          "  \t",
		"only commas":    ",",
		"trailing comma": "a.example.com,",
		"a url":          "a.example.com,https://b.example.com",
		"a port":         "a.example.com:443",
		"a wildcard":     "*.example.com",
		"quoted":         `"a.example.com"`,
		"spaces":         "a.example.com b.example.com",
	} {
		t.Run(name, func(t *testing.T) {
			l := ParseLockList(raw)
			if l.Err() == nil || !IsUnavailable(l.Err()) {
				t.Fatalf("Err = %v, want unavailable", l.Err())
			}
			for _, shape := range notSelf {
				if err := l.Check("other.example.com", shape); !IsUnavailable(err) {
					t.Errorf("%s: %v, want unavailable", shape, err)
				}
			}
			if err := l.Check("a.example.com", AccessSelf); err != nil {
				t.Errorf("self: %v", err)
			}
		})
	}
	var zero LockList
	if zero.Check("a.example.com", AccessGated) == nil {
		t.Error("the zero value must permit only self")
	}
}

func TestLockList_Check(t *testing.T) {
	l := ParseLockList(" A.Example.com. , b.example.com")
	if l.Err() != nil {
		t.Fatal(l.Err())
	}
	for _, shape := range notSelf {
		if err := l.Check("a.example.com", shape); !errors.Is(err, ErrRefused) {
			t.Errorf("%s on a locked host: %v, want refused", shape, err)
		}
		if err := l.Check("c.example.com", shape); err != nil {
			t.Errorf("%s on an unlocked host: %v", shape, err)
		}
	}
	if err := l.Check("a.example.com", AccessSelf); err != nil {
		t.Errorf("self: %v", err)
	}
}

// A forbidden shape publishes nothing: no application, no ingress route, no
// record, and no prune.
func TestEnsure_AForbiddenShapeWritesNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		list string
		want StepStatus
	}{
		"locked":    {"interlock.zerogravity.industries", StepRefused},
		"unset":     {"", StepUnavailable},
		"malformed": {"oops,", StepUnavailable},
	} {
		for _, shape := range notSelf {
			t.Run(name+"/"+string(shape), func(t *testing.T) {
				spec := tunnelledSpec()
				spec.Hostname, spec.Access = "interlock.zerogravity.industries", shape
				access := absent(model.ResourceAccessApp, "app-1")
				dns := absent(model.ResourceDNSRecord, "rec-1")
				route := absent(model.ResourceTunnelRoute, "")
				st := newStore()
				st.put(model.ServiceResource{ServiceKey: spec.Key, Hostname: spec.Hostname, Kind: model.ResourceAccessApp, ExternalID: "app-1"})
				svc := New(st, NewRegistry(access, dns, route), WithTunnels(prodTunnels()), WithLockList(ParseLockList(tc.list)))

				res, err := svc.Ensure(context.Background(), Request{Spec: spec, Apply: true, Actor: "cli", Prune: true})
				if err != nil {
					t.Fatal(err)
				}
				wantStatus(t, res, model.ResourceAccessApp, tc.want)
				wantStatus(t, res, model.ResourceTunnelRoute, StepBlocked)
				wantStatus(t, res, model.ResourceDNSRecord, StepBlocked)
				for _, p := range []*fakeProv{access, dns, route} {
					if p.ensures != 0 || p.teardowns != 0 {
						t.Errorf("%s: ensures %d, teardowns %d", p.kind, p.ensures, p.teardowns)
					}
				}
				if f := findingFor(t, res, model.ResourceAccessApp); !strings.Contains(f.Err, "PURSER_OWNER_ONLY_HOSTS") {
					t.Errorf("err %q does not name the setting", f.Err)
				}
			})
		}
	}
}

// An Access step that could not settle who may reach the hostname holds DNS for
// every shape, a bookmark included.
func TestEnsure_AnUnsettledAccessStepHoldsDNSAndPrunes(t *testing.T) {
	for name, inspectErr := range map[string]error{
		"refused":     ErrRefused,
		"unavailable": ErrUnavailable,
		"unread":      errors.New("503"),
	} {
		for _, shape := range []AccessShape{AccessBookmark, AccessNone} {
			// A record that is already correct is not "blocked", so the prune
			// has to be held by the Access step itself.
			for dnsName, dns := range map[string]*fakeProv{
				"new record":     absent(model.ResourceDNSRecord, "rec-1"),
				"record correct": present(model.ResourceDNSRecord, "rec-1", "zone-1"),
			} {
				t.Run(name+"/"+string(shape)+"/"+dnsName, func(t *testing.T) {
					spec := directSpec()
					spec.Access = shape
					access := &fakeProv{kind: model.ResourceAccessApp, inspectErr: inspectErr}
					route := &fakeProv{kind: model.ResourceTunnelRoute}
					st := newStore()
					st.put(model.ServiceResource{ServiceKey: spec.Key, Hostname: spec.Hostname, Kind: model.ResourceTunnelRoute, ParentID: "t"})
					svc := newTestService(st, NewRegistry(access, dns, route))

					res, err := svc.Ensure(context.Background(), Request{Spec: spec, Apply: true, Actor: "cli", Prune: true})
					if err != nil {
						t.Fatal(err)
					}
					if dnsName == "new record" {
						wantStatus(t, res, model.ResourceDNSRecord, StepBlocked)
					}
					if dns.ensures != 0 || access.ensures != 0 || route.teardowns != 0 {
						t.Errorf("writes: dns %d, access %d, route teardowns %d", dns.ensures, access.ensures, route.teardowns)
					}
				})
			}
		}
	}
}

func TestEnsure_NoneOnAGatedHostnameIsRefusedEvenWithPrune(t *testing.T) {
	spec := directSpec()
	spec.Access = AccessNone
	access := present(model.ResourceAccessApp, "app-1", "acct")
	dns := absent(model.ResourceDNSRecord, "rec-1")
	st := newStore()
	st.put(model.ServiceResource{ServiceKey: spec.Key, Hostname: spec.Hostname, Kind: model.ResourceAccessApp, ExternalID: "app-1"})
	svc := newTestService(st, NewRegistry(access, dns))

	res, err := svc.Ensure(context.Background(), Request{Spec: spec, Apply: true, Actor: "cli", Prune: true})
	if err != nil {
		t.Fatal(err)
	}
	wantStatus(t, res, model.ResourceAccessApp, StepRefused)
	wantStatus(t, res, model.ResourceDNSRecord, StepBlocked)
	if access.teardowns != 0 || access.ensures != 0 || dns.ensures != 0 || st.removals != 0 {
		t.Errorf("writes: access %d/%d, dns %d, removals %d", access.ensures, access.teardowns, dns.ensures, st.removals)
	}
}
