package endpointpool

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newLatencyPool(t *testing.T, bases ...string) *Pool {
	t.Helper()
	p, err := New(strings.Join(bases, ","))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// feedProbeRound appends one probe sample per listed endpoint and then runs the
// end-of-round retier, exactly like probeAll does.
func feedProbeRound(t *testing.T, p *Pool, latencies map[string]time.Duration) {
	t.Helper()
	for base, d := range latencies {
		p.markProbeSuccess(base, d)
	}
	p.mu.Lock()
	p.retierLocked()
	p.mu.Unlock()
}

func feedRepeated(t *testing.T, p *Pool, rounds int, latencies map[string]time.Duration) {
	t.Helper()
	for i := 0; i < rounds; i++ {
		feedProbeRound(t, p, latencies)
	}
}

func entryByBase(t *testing.T, p *Pool, base string) Entry {
	t.Helper()
	for _, e := range p.Snapshot() {
		if e.Base == base {
			return e
		}
	}
	t.Fatalf("endpoint %s not in snapshot", base)
	return Entry{}
}

func countPicks(p *Pool, n int) map[string]int {
	counts := map[string]int{}
	for i := 0; i < n; i++ {
		base, ok := p.Pick()
		if !ok {
			continue
		}
		counts[base]++
	}
	return counts
}

func TestLatencyNoMeasurementsKeepsRoundRobin(t *testing.T) {
	p := newLatencyPool(t, "https://a.example", "https://b.example", "https://c.example", "https://d.example")
	var got []string
	for i := 0; i < 5; i++ {
		base, ok := p.Pick()
		if !ok {
			t.Fatal("Pick failed")
		}
		got = append(got, strings.TrimPrefix(base, "https://"))
	}
	want := []string{"a.example", "b.example", "c.example", "d.example", "a.example"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("picks = %v, want %v", got, want)
	}
}

func TestLatencyPreferredTierExcludesSlowEndpoint(t *testing.T) {
	a, b, c, cf := "https://a.example", "https://b.example", "https://c.example", "https://cf.example"
	p := newLatencyPool(t, a, b, c, cf)
	feedProbeRound(t, p, map[string]time.Duration{a: 48 * time.Millisecond, b: 52 * time.Millisecond, c: 61 * time.Millisecond, cf: 1300 * time.Millisecond})
	counts := countPicks(p, 300)
	if counts[a] != 100 || counts[b] != 100 || counts[c] != 100 || counts[cf] != 0 {
		t.Fatalf("pick counts = %v, want 100/100/100/0", counts)
	}
	if entryByBase(t, p, cf).Preferred {
		t.Fatal("slow CF endpoint should not be preferred")
	}
}

func TestLatencyEqualEndpointsShareEqually(t *testing.T) {
	bases := []string{"https://a.example", "https://b.example", "https://c.example", "https://d.example"}
	p := newLatencyPool(t, bases...)
	lat := map[string]time.Duration{}
	for _, base := range bases {
		lat[base] = 50 * time.Millisecond
	}
	feedRepeated(t, p, 3, lat)
	counts := countPicks(p, 400)
	for _, base := range bases {
		if counts[base] != 100 {
			t.Fatalf("counts = %v, want 100 each", counts)
		}
	}
}

func TestLatencySingleEndpointAlwaysReturned(t *testing.T) {
	a := "https://a.example"
	p := newLatencyPool(t, a)
	feedProbeRound(t, p, map[string]time.Duration{a: 3 * time.Second})
	if got, ok := p.Pick(); !ok || got != a {
		t.Fatalf("Pick = %q,%v", got, ok)
	}
	p.MarkFailure(a, errors.New("down"))
	for i := 0; i < 3; i++ {
		if got, ok := p.Pick(); !ok || got != a {
			t.Fatalf("Pick after failure = %q,%v, want unhealthy fallback %q", got, ok, a)
		}
	}
}

func TestLatencyRequestDurationsDoNotAffectSelection(t *testing.T) {
	a, b := "https://a.example", "https://b.example"
	p := newLatencyPool(t, a, b)
	feedProbeRound(t, p, map[string]time.Duration{a: 50 * time.Millisecond, b: 1300 * time.Millisecond})
	before := p.Snapshot()
	for i := 0; i < 10; i++ {
		p.MarkSuccess(a, 25*time.Second) // e.g. long-poll pull / file transfer
		p.MarkSuccess(b, time.Millisecond)
	}
	after := p.Snapshot()
	for i := range before {
		if before[i].Score != after[i].Score || before[i].Preferred != after[i].Preferred || before[i].Samples != after[i].Samples {
			t.Fatalf("request MarkSuccess changed selection state for %s: before=%+v after=%+v", before[i].Base, before[i], after[i])
		}
	}
	ea, eb := entryByBase(t, p, a), entryByBase(t, p, b)
	if ea.Latency != 25*time.Second || eb.Latency != time.Millisecond {
		t.Fatalf("diagnostic latency not updated: a=%s b=%s", ea.Latency, eb.Latency)
	}
	if ea.Score != 50*time.Millisecond || eb.Score != 1300*time.Millisecond {
		t.Fatalf("scores changed by request durations: a=%s b=%s", ea.Score, eb.Score)
	}
	if counts := countPicks(p, 20); counts[b] != 0 || counts[a] != 20 {
		t.Fatalf("tier changed by request durations: %v", counts)
	}
}

func TestLatencyStartupMeasuredEndpointTakesOverThenPeersJoin(t *testing.T) {
	a, b := "https://a.example", "https://b.example"
	p := newLatencyPool(t, a, b)
	feedProbeRound(t, p, map[string]time.Duration{b: 50 * time.Millisecond})
	if !entryByBase(t, p, b).Preferred || entryByBase(t, p, a).Preferred {
		t.Fatalf("after only b measured: a=%+v b=%+v", entryByBase(t, p, a), entryByBase(t, p, b))
	}
	feedProbeRound(t, p, map[string]time.Duration{a: 52 * time.Millisecond})
	if !entryByBase(t, p, a).Preferred || !entryByBase(t, p, b).Preferred {
		t.Fatalf("after a measured: a=%+v b=%+v", entryByBase(t, p, a), entryByBase(t, p, b))
	}
}

func TestLatencyMedianRequiresThreeSlowOrGoodProbes(t *testing.T) {
	a, b := "https://a.example", "https://b.example"
	p := newLatencyPool(t, a, b)
	feedRepeated(t, p, 5, map[string]time.Duration{a: 50 * time.Millisecond, b: 50 * time.Millisecond})
	if !entryByBase(t, p, b).Preferred {
		t.Fatal("b should start in the tier")
	}
	// Three slow probes: still in after 1 and 2, leaves on the 3rd.
	wantIn := []bool{true, true, false}
	for i, want := range wantIn {
		feedProbeRound(t, p, map[string]time.Duration{b: 400 * time.Millisecond})
		if got := entryByBase(t, p, b).Preferred; got != want {
			t.Fatalf("after slow probe %d: preferred=%v, want %v", i+1, got, want)
		}
	}
	// Three good probes: stays out after 1 and 2, rejoins on the 3rd.
	wantIn = []bool{false, false, true}
	for i, want := range wantIn {
		feedProbeRound(t, p, map[string]time.Duration{b: 50 * time.Millisecond})
		if got := entryByBase(t, p, b).Preferred; got != want {
			t.Fatalf("after good probe %d: preferred=%v, want %v", i+1, got, want)
		}
	}
}

func tierMembershipAfter(t *testing.T, best, cand time.Duration, startIn bool) bool {
	t.Helper()
	a, b := "https://best.example", "https://cand.example"
	p := newLatencyPool(t, a, b)
	feedRepeated(t, p, latencyWindow, map[string]time.Duration{a: best})
	if startIn {
		feedRepeated(t, p, latencyWindow, map[string]time.Duration{b: best})
		if !entryByBase(t, p, b).Preferred {
			t.Fatal("setup: candidate should start in tier")
		}
	} else {
		feedRepeated(t, p, latencyWindow, map[string]time.Duration{b: 4 * time.Second})
		if entryByBase(t, p, b).Preferred {
			t.Fatal("setup: candidate should start outside tier")
		}
	}
	feedRepeated(t, p, 3, map[string]time.Duration{b: cand})
	return entryByBase(t, p, b).Preferred
}

func TestLatencyTierBandEdges(t *testing.T) {
	const best = 50 * time.Millisecond
	// best=50ms: enter limit = 50+max(25,30)=80ms; exit limit = 50+max(50,60)=110ms.
	cases := []struct {
		name     string
		cand     time.Duration
		startIn  bool
		wantPref bool
	}{
		{"81ms outside stays out", 81 * time.Millisecond, false, false},
		{"80ms enters", 80 * time.Millisecond, false, true},
		{"110ms member stays", 110 * time.Millisecond, true, true},
		{"111ms member leaves", 111 * time.Millisecond, true, false},
		{"100ms non-member stays out", 100 * time.Millisecond, false, false},
	}
	for _, tc := range cases {
		if got := tierMembershipAfter(t, best, tc.cand, tc.startIn); got != tc.wantPref {
			t.Fatalf("%s: preferred=%v, want %v", tc.name, got, tc.wantPref)
		}
	}
}

func TestLatencyCFJitterNeverChangesTier(t *testing.T) {
	fast := []string{"https://a.example", "https://b.example", "https://c.example"}
	cf := "https://cf.example"
	p := newLatencyPool(t, append(append([]string{}, fast...), cf)...)
	base := map[string]time.Duration{}
	for _, f := range fast {
		base[f] = 50 * time.Millisecond
	}
	base[cf] = 1300 * time.Millisecond
	feedRepeated(t, p, 3, base)
	rng := rand.New(rand.NewSource(42))
	for round := 0; round < 2000; round++ {
		lat := map[string]time.Duration{}
		for _, f := range fast {
			lat[f] = time.Duration(45+rng.Intn(16)) * time.Millisecond
		}
		if rng.Intn(100) < 5 {
			p.MarkFailure(cf, errors.New("probe timeout"))
		} else {
			lat[cf] = time.Duration(1300+rng.Intn(3901)) * time.Millisecond
		}
		feedProbeRound(t, p, lat)
		if entryByBase(t, p, cf).Preferred {
			t.Fatalf("round %d: CF joined the preferred tier", round)
		}
		for _, f := range fast {
			if !entryByBase(t, p, f).Preferred {
				t.Fatalf("round %d: fast endpoint %s left the tier", round, f)
			}
		}
	}
}

func TestLatencyFailoverOrder(t *testing.T) {
	a, b, c, d, e, f := "https://a.example", "https://b.example", "https://c.example", "https://d.example", "https://e.example", "https://f.example"
	p := newLatencyPool(t, a, b, c, d, e, f)
	feedRepeated(t, p, 3, map[string]time.Duration{a: 50 * time.Millisecond, b: 50 * time.Millisecond, c: 300 * time.Millisecond, d: 400 * time.Millisecond})
	// e is healthy but unmeasured; f is unhealthy.
	p.MarkFailure(f, errors.New("down"))

	var order []string
	tried := map[string]bool{}
	for {
		base, ok := p.PickExcluding(tried)
		if !ok {
			break
		}
		if tried[base] {
			t.Fatalf("endpoint %s returned twice", base)
		}
		tried[base] = true
		order = append(order, base)
	}
	if len(order) != 6 {
		t.Fatalf("failover order = %v, want 6 unique endpoints", order)
	}
	if !((order[0] == a && order[1] == b) || (order[0] == b && order[1] == a)) {
		t.Fatalf("first two picks should be the tier {a,b}, got %v", order[:2])
	}
	wantTail := []string{c, d, e, f}
	for i, want := range wantTail {
		if order[2+i] != want {
			t.Fatalf("failover order = %v, want tail %v (standby by score, unmeasured last, unhealthy last)", order, wantTail)
		}
	}
}

func TestLatencyFailureClearsSamplesAndColdWarmProbe(t *testing.T) {
	a, b := "https://a.example", "https://b.example"
	p := newLatencyPool(t, a, b)
	feedRepeated(t, p, 3, map[string]time.Duration{a: 50 * time.Millisecond, b: 50 * time.Millisecond})
	p.MarkFailure(b, errors.New("reset"))
	eb := entryByBase(t, p, b)
	if eb.Healthy || eb.Preferred || eb.Samples != 0 {
		t.Fatalf("after failure: %+v, want unhealthy, not preferred, 0 samples", eb)
	}
	feedProbeRound(t, p, map[string]time.Duration{b: 2 * time.Second}) // cold connection
	if entryByBase(t, p, b).Preferred {
		t.Fatal("cold probe (2s) should not rejoin the tier yet")
	}
	feedProbeRound(t, p, map[string]time.Duration{b: 50 * time.Millisecond}) // warm connection
	if !entryByBase(t, p, b).Preferred {
		t.Fatal("warm probe should bring the endpoint back into the tier")
	}
}

func TestLatencyOnlySlowHealthyThenFastRecovers(t *testing.T) {
	fast, cf := "https://fast.example", "https://cf.example"
	p := newLatencyPool(t, fast, cf)
	feedProbeRound(t, p, map[string]time.Duration{fast: 50 * time.Millisecond, cf: 1300 * time.Millisecond})
	if entryByBase(t, p, cf).Preferred {
		t.Fatal("setup: CF should be standby while fast is healthy")
	}
	p.MarkFailure(fast, errors.New("down"))
	if !entryByBase(t, p, cf).Preferred {
		t.Fatal("when only CF is healthy it should become the tier")
	}
	feedProbeRound(t, p, map[string]time.Duration{fast: 50 * time.Millisecond})
	if !entryByBase(t, p, fast).Preferred || entryByBase(t, p, cf).Preferred {
		t.Fatalf("after fast recovery: fast=%+v cf=%+v", entryByBase(t, p, fast), entryByBase(t, p, cf))
	}
}

func TestLatencyAllFailedThenRequestSuccessFormsTier(t *testing.T) {
	a, b := "https://a.example", "https://b.example"
	p := newLatencyPool(t, a, b)
	feedProbeRound(t, p, map[string]time.Duration{a: 50 * time.Millisecond, b: 50 * time.Millisecond})
	p.MarkFailure(a, errors.New("down"))
	p.MarkFailure(b, errors.New("down"))
	if entryByBase(t, p, a).Preferred || entryByBase(t, p, b).Preferred {
		t.Fatal("nothing should be preferred when all endpoints are unhealthy")
	}
	p.MarkSuccess(a, time.Second)
	ea := entryByBase(t, p, a)
	if !ea.Healthy || !ea.Preferred || ea.Samples != 0 {
		t.Fatalf("after request success on all-failed pool: %+v, want healthy preferred unmeasured", ea)
	}
	if got, ok := p.Pick(); !ok || got != a {
		t.Fatalf("Pick = %q,%v, want %q", got, ok, a)
	}
}

func TestLatencySetDynamicAddRefreshRemove(t *testing.T) {
	s, d := "https://static.example", "https://dyn.example"
	p := newLatencyPool(t, s)
	feedRepeated(t, p, 5, map[string]time.Duration{s: 200 * time.Millisecond})
	if !entryByBase(t, p, s).Preferred {
		t.Fatal("setup: static endpoint should be in tier")
	}
	p.SetDynamic([]string{d})
	ed := entryByBase(t, p, d)
	if ed.Healthy || ed.Preferred || ed.Samples != 0 {
		t.Fatalf("new dynamic endpoint = %+v, want unhealthy unmeasured not preferred", ed)
	}
	// Its first probe makes it healthy with one fast sample: it takes over.
	feedProbeRound(t, p, map[string]time.Duration{d: 50 * time.Millisecond})
	if !entryByBase(t, p, d).Preferred || entryByBase(t, p, s).Preferred {
		t.Fatalf("after dyn probe: s=%+v d=%+v", entryByBase(t, p, s), entryByBase(t, p, d))
	}
	// Refresh keeps the same entry state.
	feedRepeated(t, p, 2, map[string]time.Duration{d: 50 * time.Millisecond})
	p.SetDynamic([]string{d})
	ed = entryByBase(t, p, d)
	if !ed.Healthy || !ed.Preferred || ed.Samples != 3 {
		t.Fatalf("after refresh: %+v, want healthy preferred with 3 samples", ed)
	}
	// Removing the best dynamic endpoint recomputes the tier: slow static rejoins.
	p.SetDynamic(nil)
	if !entryByBase(t, p, s).Preferred {
		t.Fatalf("after removing best dynamic endpoint: static=%+v, want preferred again", entryByBase(t, p, s))
	}
}

func checkInvariants(t *testing.T, p *Pool, context string) {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	anyHealthy, anyPreferred := false, false
	for _, item := range p.items {
		if item.preferred && !item.healthy {
			t.Fatalf("%s: invariant broken: %s preferred but unhealthy", context, item.base)
		}
		if len(item.samples) > latencyWindow {
			t.Fatalf("%s: %s has %d samples > window %d", context, item.base, len(item.samples), latencyWindow)
		}
		if !item.healthy && len(item.samples) != 0 {
			t.Fatalf("%s: unhealthy %s kept %d samples", context, item.base, len(item.samples))
		}
		if item.healthy {
			anyHealthy = true
		}
		if item.preferred {
			anyPreferred = true
		}
	}
	if anyHealthy && !anyPreferred {
		t.Fatalf("%s: invariant broken: healthy endpoints exist but the preferred tier is empty", context)
	}
}

func TestLatencyRandomizedInvariantsAndFullVisit(t *testing.T) {
	static := []string{"https://a.example", "https://b.example", "https://c.example", "https://d.example", "https://e.example"}
	dyn := []string{"https://d1.example", "https://d2.example"}
	p := newLatencyPool(t, static...)
	rng := rand.New(rand.NewSource(7))
	all := append(append([]string{}, static...), dyn...)
	for i := 0; i < 20000; i++ {
		base := all[rng.Intn(len(all))]
		switch rng.Intn(10) {
		case 0, 1, 2, 3:
			p.markProbeSuccess(base, time.Duration(1+rng.Intn(2000))*time.Millisecond)
		case 4:
			p.mu.Lock()
			p.retierLocked()
			p.mu.Unlock()
		case 5:
			p.MarkSuccess(base, time.Duration(1+rng.Intn(30000))*time.Millisecond)
		case 6:
			p.MarkFailure(base, errors.New("injected"))
		case 7:
			if rng.Intn(10) == 0 {
				if rng.Intn(2) == 0 {
					p.SetDynamic(dyn)
				} else {
					p.SetDynamic(nil)
				}
			}
		case 8:
			if _, ok := p.Pick(); !ok {
				t.Fatalf("op %d: Pick returned no endpoint", i)
			}
		case 9:
			_ = p.Snapshot()
		}
		checkInvariants(t, p, fmt.Sprintf("op %d", i))
		if i%50 == 0 {
			tried := map[string]bool{}
			seen := 0
			for {
				got, ok := p.PickExcluding(tried)
				if !ok {
					break
				}
				if tried[got] {
					t.Fatalf("op %d: PickExcluding returned %s twice", i, got)
				}
				tried[got] = true
				seen++
			}
			if seen != p.Len() {
				t.Fatalf("op %d: PickExcluding visited %d endpoints, pool has %d", i, seen, p.Len())
			}
		}
	}
}

func TestLatencyConcurrentAccess(t *testing.T) {
	static := []string{"https://a.example", "https://b.example", "https://c.example"}
	dyn := []string{"https://d.example"}
	p := newLatencyPool(t, static...)
	all := append(append([]string{}, static...), dyn...)
	var wg sync.WaitGroup
	errCh := make(chan error, 16)
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(int64(g + 1)))
			for i := 0; i < 1500; i++ {
				base := all[rng.Intn(len(all))]
				switch rng.Intn(8) {
				case 0, 1:
					p.markProbeSuccess(base, time.Duration(1+rng.Intn(500))*time.Millisecond)
				case 2:
					p.MarkSuccess(base, time.Duration(1+rng.Intn(1000))*time.Millisecond)
				case 3:
					p.MarkFailure(base, errors.New("injected"))
				case 4:
					if _, ok := p.Pick(); !ok {
						errCh <- errors.New("Pick returned no endpoint")
						return
					}
				case 5:
					p.PickExcluding(map[string]bool{base: true})
				case 6:
					_ = p.Snapshot()
				case 7:
					if g == 0 {
						if rng.Intn(2) == 0 {
							p.SetDynamic(dyn)
						} else {
							p.SetDynamic(nil)
						}
					}
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	checkInvariants(t, p, "after concurrent run")
}

func TestLatencyProbeAllFastVersusSlowServer(t *testing.T) {
	const probeJSON = `{"status":"success","message":"","data":{"version":"v-test","hash":"h"}}`
	var fastNew, slowNew atomic.Int32
	newServer := func(delay time.Duration, counter *atomic.Int32) *httptest.Server {
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/version" {
				http.NotFound(w, r)
				return
			}
			if delay > 0 {
				time.Sleep(delay)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(probeJSON))
		}))
		srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
			if st == http.StateNew {
				counter.Add(1)
			}
		}
		srv.Start()
		return srv
	}
	fast := newServer(0, &fastNew)
	defer fast.Close()
	slow := newServer(250*time.Millisecond, &slowNew)
	defer slow.Close()

	p, err := New(fast.URL + "," + slow.URL)
	if err != nil {
		t.Fatal(err)
	}
	for round := 0; round < 3; round++ {
		p.probeAll(context.Background())
	}
	if !entryByBase(t, p, fast.URL).Preferred || entryByBase(t, p, slow.URL).Preferred {
		t.Fatalf("after probeAll: fast=%+v slow=%+v", entryByBase(t, p, fast.URL), entryByBase(t, p, slow.URL))
	}
	ef, es := entryByBase(t, p, fast.URL), entryByBase(t, p, slow.URL)
	if ef.Samples != 3 || es.Samples != 3 {
		t.Fatalf("samples fast=%d slow=%d, want 3/3", ef.Samples, es.Samples)
	}
	if ef.Score >= es.Score {
		t.Fatalf("scores fast=%s slow=%s, want fast < slow", ef.Score, es.Score)
	}
	if fastNew.Load() != 1 || slowNew.Load() != 1 {
		t.Fatalf("new TCP connections fast=%d slow=%d over 3 probe rounds, want 1/1 (connection reuse)", fastNew.Load(), slowNew.Load())
	}
}

// Latency drift must be applied by probeAll itself, without a manual retier.
func TestLatencyProbeAllAppliesDrift(t *testing.T) {
	var delay atomic.Int64
	handler := func(slow bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if slow {
				time.Sleep(time.Duration(delay.Load()))
			}
			_, _ = w.Write([]byte(`{"status":"success","data":{"version":"v"}}`))
		}
	}
	a, b := httptest.NewServer(handler(false)), httptest.NewServer(handler(true))
	defer a.Close()
	defer b.Close()
	p := newLatencyPool(t, a.URL, b.URL)
	p.probeAll(context.Background())
	if !entryByBase(t, p, b.URL).Preferred {
		t.Fatal("setup: b should start in the tier")
	}
	delay.Store(int64(250 * time.Millisecond))
	for i := 0; i < 3; i++ {
		p.probeAll(context.Background())
	}
	if entryByBase(t, p, b.URL).Preferred {
		t.Fatal("b slowed down for 3 rounds but is still preferred")
	}
}
