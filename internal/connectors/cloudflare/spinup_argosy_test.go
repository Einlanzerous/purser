package cloudflare

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/Einlanzerous/purser/internal/model"
	"github.com/Einlanzerous/purser/internal/spinup"
)

// The epic's stated first exercise, and the reason PRSR-31 names Argosy rather
// than a greenfield hostname: run the whole axis against a service that is
// *already up*.
//
// "A spin-up tool that cannot recognise an existing deployment is one nobody
// will point at production." Argosy's edge predates this axis entirely — a
// static A record and a launcher tile somebody made in the dashboard — so the
// honest test is that all three steps report no-ops and nothing upstream is
// touched. That exercises the reconcile paths, which is where the mistakes are,
// rather than the happy path.
//
// It runs the three real provisioners through the real orchestrator. Each points
// at its own fake, which the live API would serve from one host; that difference
// is invisible to everything being asserted here, and keeping the fakes separate
// keeps each one the shape its own tests already pin.
//
// PRSR-38 ran this for real, and the fixture below is what it corrected. The
// first live plan reported `update` on the Access step, not `adopt`, because the
// tile Cloudflare actually returns carries a logo and the old liveBookmark did
// not. Spec and fake had agreed by construction, so the suite was asserting the
// model rather than the API — the exact trap CLAUDE.md names, reached through
// fixture *data* rather than through a wire shape.

// argosySpec is the pilot: direct path, static endpoint, bookmark tile, no
// tunnel. The Access application's name defaults to the service key.
//
// logo is a parameter rather than a constant because omitting it is not "no
// opinion" and it used not to be safe: resolveLogo read an empty spec logo as an
// instruction to clear whatever was there, so a forgotten flag stripped a
// working tile. Since PRSR-37 an omitted logo normalizes to spinup.LogoPlacard
// and clears nothing — only spinup.LogoNone does. Both halves are exercised:
// TestArgosy_AnOmittedLogoNoLongerClearsTheLiveOne and
// TestArgosy_LogoNoneStillClearsTheLiveOne.
func argosySpec(logo string) spinup.ServiceSpec {
	return spinup.ServiceSpec{
		Key:      "argosy",
		Hostname: "argosy." + testZoneName,
		Mode:     spinup.ModeDirect,
		Upstream: "100.64.0.7",
		Access:   spinup.AccessBookmark,
		Logo:     spinup.LogoRef(logo),
	}
}

// liveBookmark is the tile as the live API returns it, not as the spec imagines
// it. Every key here was observed in the real response on 2026-08-26 (PRSR-38);
// the values are anonymised only where they are ids.
//
// Three of them are the point. `logo_url` is set on the real application, which
// is what the old fixture missed. `tags` and `policies` are keys this package
// models nowhere at all, and they survive an update solely because rawApp is a
// map — decode them into a struct and a full-replacement PUT hands Cloudflare an
// object with both deleted.
func liveBookmark(logo string) map[string]any {
	return map[string]any{
		"id":                   "ca46c5aa-9a07-4545-bfd0-7dd7bb00b3ef",
		"uid":                  "ca46c5aa-9a07-4545-bfd0-7dd7bb00b3ef",
		"aud":                  "52962a8a84949a394edfbd19409a2118beb464d620900c44ceb616d5e1b09430",
		"type":                 "bookmark",
		"name":                 "argosy",
		"created_at":           "2026-07-23T21:05:54Z",
		"updated_at":           "2026-08-16T05:22:44Z",
		"domain":               "https://argosy." + testZoneName,
		"app_launcher_visible": true,
		"logo_url":             logo,
		"tags":                 []any{},
		"policies":             []any{},
	}
}

// argosyEdge wires the three real provisioners over fakes and returns the
// orchestrator, the store, and the two fakes a test asserts writes against.
//
// logoClient may be nil for a spec that names no logo, which never fetches one.
func argosyEdge(t *testing.T, z *fakeZone, apps *accessAPI, logoClient *http.Client, logos LogoResolver) (*spinup.Service, *memStore) {
	t.Helper()
	access := newAccessWithBase(t, apps.server(t).URL, AccessConfig{
		APIToken:  "cf_token",
		AccountID: "acct123",
		GroupID:   "group123",
		// The fake account's shared policies name testGroup, so the members one
		// is not verifiable here and a gated spec reaches the list read.
		SelfPolicyID:    testSelfPolicy,
		MembersPolicyID: testMembersPolicy,
		LogoClient:      logoClient,
		Logos:           logos,
	})
	// The tunnel provisioner is registered even though a direct spec never calls
	// for it. That is the point: the step is reported as `skipped` rather than
	// omitted, so silence about the tunnel can never be read as "the tunnel is
	// fine". Its fake is deliberately absent — a direct spec must not reach it,
	// and an unreachable base URL is how this test would notice if it did.
	tunnel := newTunnelWithBase(t, "http://127.0.0.1:1", TunnelConfig{
		APIToken: "cf_token", AccountID: "acct123",
	})
	st := newMemStore()
	svc := newSpinup(st, spinup.NewRegistry(dnsFor(t, z), access, tunnel))
	return svc, st
}

// findingFor pulls one kind's line out of a result. Every kind always has one,
// so a missing line is a bug rather than nothing to say.
func findingFor(t *testing.T, res *spinup.Result, kind model.ResourceKind) spinup.StepFinding {
	t.Helper()
	for _, f := range res.Findings {
		if f.Kind == kind {
			return f
		}
	}
	t.Fatalf("no %s finding in %+v", kind, res.Findings)
	return spinup.StepFinding{}
}

// The headline: Argosy as it stands. The plan adopts what is there and writes
// nothing; the apply records the rows and still calls nothing upstream.
func TestArgosy_AlreadyUpIsAdoptedWithoutTouchingTheEdge(t *testing.T) {
	ctx := context.Background()
	logo := logoServer(t, http.StatusOK, "image/png")
	z := newZone(dnsRecord{Type: "A", Name: "argosy." + testZoneName, Content: "100.64.0.7", TTL: 1})
	apps := &accessAPI{apps: []map[string]any{liveBookmark(logo.URL)}}
	svc, st := argosyEdge(t, z, apps, logo.Client(), nil)
	spec := argosySpec(logo.URL)

	plan, err := svc.Ensure(ctx, spinup.Request{Spec: spec})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	// Upstream is correct and Purser holds no row, so both real steps are
	// adopts: the fix is a row, not an API call.
	for _, kind := range []model.ResourceKind{model.ResourceDNSRecord, model.ResourceAccessApp} {
		if f := findingFor(t, plan, kind); f.Status != spinup.StepAdopt {
			t.Errorf("%s: want adopt for an already-correct resource, got %s (detail=%q err=%q)",
				kind, f.Status, f.Detail, f.Err)
		}
	}
	if f := findingFor(t, plan, model.ResourceTunnelRoute); f.Status != spinup.StepSkipped {
		t.Errorf("a direct spec has no ingress route, want skipped, got %s (%s)", f.Status, f.Err)
	}
	if z.writes() != 0 {
		t.Errorf("a plan must not write to the zone: %v", z.callLog())
	}
	if apps.lastMethod != "" && apps.lastMethod != "GET" {
		t.Errorf("a plan must only read the Access API, last call was %s %s", apps.lastMethod, apps.lastPath)
	}

	applied, err := svc.Ensure(ctx, spinup.Request{Spec: spec, Apply: true, Actor: "cli"})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	for _, kind := range []model.ResourceKind{model.ResourceDNSRecord, model.ResourceAccessApp} {
		f := findingFor(t, applied, kind)
		if f.Status != spinup.StepAdopt || !f.Applied {
			t.Errorf("%s: want an applied adopt, got %s applied=%v err=%q", kind, f.Status, f.Applied, f.Err)
		}
		row, ok := st.rows[rowKey(spec.Hostname, kind)]
		if !ok {
			t.Fatalf("%s: the adopt should have recorded a row", kind)
		}
		if row.ExternalID == "" || row.ExternalID != f.ExternalID {
			t.Errorf("%s: the row must carry the live id so a teardown can target it, got %q want %q",
				kind, row.ExternalID, f.ExternalID)
		}
		if row.ServiceKey != "argosy" {
			t.Errorf("%s: the row should be attributed to the service, got %q", kind, row.ServiceKey)
		}
	}
	// The whole claim of this test: an adopt is a row and nothing else.
	if z.writes() != 0 {
		t.Errorf("an adopt must touch nothing upstream, the zone took %d write(s): %v", z.writes(), z.callLog())
	}
	if apps.lastMethod != "GET" {
		t.Errorf("an adopt must touch nothing upstream, the Access API took a %s %s", apps.lastMethod, apps.lastPath)
	}
	if len(apps.deleted) != 0 {
		t.Errorf("nothing should have been deleted, got %v", apps.deleted)
	}
}

// PRSR-38's live finding, and PRSR-37's answer to it, in one test.
//
// The first live plan reported `update` on argosy: the tile carried a working
// logo, the ticket's spec named none, and an empty spec logo meant "clear it" —
// so an --apply would have stripped it. Preview-by-default was the only reason
// nothing was lost, and the fix was never to stop clearing but to stop an
// *omission* from meaning it.
//
// So the same spec that reported `update` then reports `adopt` now. The spec
// carries no logo, which normalizes to spinup.LogoPlacard; Placard has no mark
// for the slug here, so nothing is resolved and the live icon is left alone. The
// tile matches, and the apply writes back what was already there.
func TestArgosy_AnOmittedLogoNoLongerClearsTheLiveOne(t *testing.T) {
	ctx := context.Background()
	logo := logoServer(t, http.StatusOK, "image/png")
	z := newZone(dnsRecord{Type: "A", Name: "argosy." + testZoneName, Content: "100.64.0.7", TTL: 1})
	apps := &accessAPI{apps: []map[string]any{liveBookmark(logo.URL)}}
	// Placard knows other services but not this one — the chronicle case, and
	// the one that used to be indistinguishable from "remove the icon".
	logos := &fakeLogos{marks: map[string]string{"lyceum": "https://cdn.example/lyceum.png"}}
	svc, _ := argosyEdge(t, z, apps, logo.Client(), logos)

	spec := argosySpec("") // the spec as PRSR-38 first wrote it

	plan, err := svc.Ensure(ctx, spinup.Request{Spec: spec})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	f := findingFor(t, plan, model.ResourceAccessApp)
	if f.Status != spinup.StepAdopt {
		t.Fatalf("an omitted logo must not read as drift any more, want adopt, got %s (%s)", f.Status, f.Detail)
	}
	if strings.Contains(f.Detail, "spec sets none") {
		t.Errorf("an unresolved icon must never be reported as a spec asking for none: %q", f.Detail)
	}

	if _, err := svc.Ensure(ctx, spinup.Request{Spec: spec, Apply: true, Actor: "cli"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	// An adopt writes a row and makes no upstream call, so the tile is untouched
	// — but if that ever changes, the icon must survive it.
	if apps.lastMethod == "PUT" {
		if got := apps.lastBody["logo_url"]; got != logo.URL {
			t.Errorf("the live icon was not preserved: logo_url = %v, want %q", got, logo.URL)
		}
	}
}

// Clearing is still expressible, and it is still named in the plan before it
// happens. That was always the correct half of PRSR-38's finding: the problem
// was never that Purser can remove an icon, but that it could do so because
// somebody forgot a flag. Now it takes a keyword.
func TestArgosy_LogoNoneStillClearsTheLiveOne(t *testing.T) {
	ctx := context.Background()
	logo := logoServer(t, http.StatusOK, "image/png")
	z := newZone(dnsRecord{Type: "A", Name: "argosy." + testZoneName, Content: "100.64.0.7", TTL: 1})
	apps := &accessAPI{apps: []map[string]any{liveBookmark(logo.URL)}}
	svc, _ := argosyEdge(t, z, apps, logo.Client(), nil)

	spec := argosySpec(string(spinup.LogoNone))

	plan, err := svc.Ensure(ctx, spinup.Request{Spec: spec})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	f := findingFor(t, plan, model.ResourceAccessApp)
	if f.Status != spinup.StepUpdate {
		t.Fatalf("an app whose logo the spec would remove is drift, want update, got %s (%s)", f.Status, f.Detail)
	}
	// The operator has to be able to see *what* would change from the plan
	// alone, because the plan is the only thing standing between a live icon
	// and an --apply that clears it.
	for _, want := range []string{"has a logo", "spec sets none"} {
		if !strings.Contains(f.Detail, want) {
			t.Errorf("the plan must name the drift it would act on; %q missing from %q", want, f.Detail)
		}
	}
	if apps.lastMethod != "GET" {
		t.Fatalf("a plan must only read, got %s %s", apps.lastMethod, apps.lastPath)
	}

	// And the apply really does clear it — an empty string written, not the key
	// omitted, which is what makes this destructive rather than inert.
	if _, err := svc.Ensure(ctx, spinup.Request{Spec: spec, Apply: true, Actor: "cli"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if apps.lastMethod != "PUT" {
		t.Fatalf("the update should have PUT the application, got %s %s", apps.lastMethod, apps.lastPath)
	}
	got, ok := apps.lastBody["logo_url"]
	if !ok {
		t.Fatal("logo_url must be written explicitly, not omitted — omitting it carries the old value forward")
	}
	if got != "" {
		t.Errorf("the spec asked for no icon, so the write should clear it, got %q", got)
	}
	// The keys nobody models must still be there. This is the assertion that
	// fails the moment somebody decodes the application into a struct.
	for _, key := range []string{"tags", "policies"} {
		if _, ok := apps.lastBody[key]; !ok {
			t.Errorf("%q was dropped by the full-replacement PUT — rawApp exists to carry unmodelled keys through", key)
		}
	}
}

// The repair this ticket exists for: a tile whose stored URL is the wrong asset,
// repointed at Placard's mark by name.
//
// This is switchyard's case (a stored URL answering a live 404) and argosy's
// (a stored URL that resolves, to the 3.6:1 wordmark rather than the tile mark).
// Neither is fixable by a better fetch check — the second one passes every check
// there is — which is the argument for resolving by slug in the first place.
func TestArgosy_APlacardMarkRepointsAWrongLogo(t *testing.T) {
	ctx := context.Background()
	mark := logoServer(t, http.StatusOK, "image/png")
	z := newZone(dnsRecord{Type: "A", Name: "argosy." + testZoneName, Content: "100.64.0.7", TTL: 1})
	apps := &accessAPI{apps: []map[string]any{liveBookmark("https://cdn.jsdelivr.net/gh/Einlanzerous/argosy@main/assets/argosy_black_transparent.png")}}
	logos := &fakeLogos{marks: map[string]string{"argosy": mark.URL}}
	svc, _ := argosyEdge(t, z, apps, mark.Client(), logos)

	spec := argosySpec("")

	plan, err := svc.Ensure(ctx, spinup.Request{Spec: spec})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	f := findingFor(t, plan, model.ResourceAccessApp)
	if f.Status != spinup.StepUpdate {
		t.Fatalf("a tile pointed at the wrong asset is drift, want update, got %s (%s)", f.Status, f.Detail)
	}
	if !strings.Contains(f.Detail, mark.URL) {
		t.Errorf("the plan must name the url it would write; %q missing from %q", mark.URL, f.Detail)
	}

	if _, err := svc.Ensure(ctx, spinup.Request{Spec: spec, Apply: true, Actor: "cli"}); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := apps.lastBody["logo_url"]; got != mark.URL {
		t.Errorf("logo_url = %v, want Placard's mark %q", got, mark.URL)
	}
}

// Run it twice. Once the rows exist, the same spec is `ok` rather than `adopt` —
// and `Pending` drops to zero, which is what makes "nothing to do" reportable
// as distinct from "re-run with --apply".
func TestArgosy_SecondRunIsAllOKAndPendingIsZero(t *testing.T) {
	ctx := context.Background()
	logo := logoServer(t, http.StatusOK, "image/png")
	z := newZone(dnsRecord{Type: "A", Name: "argosy." + testZoneName, Content: "100.64.0.7", TTL: 1})
	apps := &accessAPI{apps: []map[string]any{liveBookmark(logo.URL)}}
	svc, _ := argosyEdge(t, z, apps, logo.Client(), nil)
	spec := argosySpec(logo.URL)

	if _, err := svc.Ensure(ctx, spinup.Request{Spec: spec, Apply: true, Actor: "cli"}); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	writesAfterFirst := z.writes()

	again, err := svc.Ensure(ctx, spinup.Request{Spec: spec})
	if err != nil {
		t.Fatalf("second plan: %v", err)
	}
	for _, kind := range []model.ResourceKind{model.ResourceDNSRecord, model.ResourceAccessApp} {
		if f := findingFor(t, again, kind); f.Status != spinup.StepOK {
			t.Errorf("%s: a recorded, correct resource is ok, got %s (%s)", kind, f.Status, f.Err)
		}
	}
	if again.Pending() != 0 {
		t.Errorf("nothing is outstanding on a service that is already up, Pending()=%d", again.Pending())
	}
	if again.Changed() != 0 {
		t.Errorf("a plan changes nothing, Changed()=%d", again.Changed())
	}
	if z.writes() != writesAfterFirst {
		t.Errorf("re-running wrote to the zone: %v", z.callLog())
	}
}

// An Access list that could not be read is not "no application", for a bookmark
// either: there may be a gate at this hostname, and publishing or repointing the
// record could take it out from behind it (SERV-509). A bookmark whose *tile*
// fails to write still publishes — TestEnsure_BookmarkAccessFailureDoesNotBlockDNS.
func TestArgosy_AnUnreadableAccessListHoldsDNSForABookmarkToo(t *testing.T) {
	ctx := context.Background()
	z := newZone()
	apps := &accessAPI{listStatus: 500}
	svc, _ := argosyEdge(t, z, apps, nil, nil)

	res, err := svc.Ensure(ctx, spinup.Request{Spec: argosySpec(""), Apply: true, Actor: "cli"})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if f := findingFor(t, res, model.ResourceAccessApp); f.Status != spinup.StepUnknown {
		t.Fatalf("a failed read is unknown, never absent, got %s", f.Status)
	}
	if f := findingFor(t, res, model.ResourceDNSRecord); f.Status != spinup.StepBlocked {
		t.Errorf("want DNS blocked, got %s (%s)", f.Status, f.Detail)
	}
	if z.writes() != 0 || len(apps.writes) != 0 {
		t.Errorf("nothing may be written: zone %v, access %v", z.callLog(), apps.writes)
	}
}

// The other half of that, and the one this axis must never get wrong: a *gated*
// service whose Access step could not be read does not get its hostname
// published. The window that closes is a service meant to be gated answering
// ungated, which is self-concealing in a way a 502 is not.
func TestArgosy_AGatedServiceHoldsDNSWhenAccessIsUnreadable(t *testing.T) {
	ctx := context.Background()
	z := newZone()
	apps := &accessAPI{listStatus: 500}
	svc, _ := argosyEdge(t, z, apps, nil, nil)

	spec := argosySpec("")
	spec.Access = spinup.AccessGated

	plan, err := svc.Ensure(ctx, spinup.Request{Spec: spec})
	if err != nil {
		t.Fatalf("plan: %v", err)
	}
	if f := findingFor(t, plan, model.ResourceDNSRecord); f.Status != spinup.StepBlocked {
		t.Fatalf("a gated service must not publish in front of an unreadable Access step, got %s (%s)", f.Status, f.Detail)
	}
	// And an apply on the same plan writes nothing, because blocked is decided
	// before the write rather than reported after one.
	applied, err := svc.Ensure(ctx, spinup.Request{Spec: spec, Apply: true, Actor: "cli"})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if f := findingFor(t, applied, model.ResourceDNSRecord); f.Status != spinup.StepBlocked {
		t.Errorf("--apply must respect the block, got %s", f.Status)
	}
	if z.writes() != 0 {
		t.Errorf("a blocked DNS step must not write: %v", z.callLog())
	}
}

// newSpinup is spinup.New with a usable lock list that names none of the hosts
// these tests use.
func newSpinup(st spinup.Store, reg *spinup.Registry, opts ...spinup.Option) *spinup.Service {
	return spinup.New(st, reg, append([]spinup.Option{spinup.WithLockList(spinup.ParseLockList("locked.example.com"))}, opts...)...)
}
