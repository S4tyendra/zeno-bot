package aichat

import (
	"errors"
	"sync"
	"testing"
	"time"

	"zeno/config"
)

func TestPublicWindow(t *testing.T) {
	cases := []struct {
		at   time.Time
		want bool
	}{
		{time.Date(2026, 12, 11, 9, 0, 0, 0, ist), true},
		{time.Date(2026, 12, 20, 23, 59, 59, 0, ist), true},
		{time.Date(2026, 12, 20, 18, 29, 59, 0, time.UTC), true}, // 23:59:59 IST on the 20th
		{time.Date(2026, 12, 20, 18, 30, 0, 0, time.UTC), false}, // 00:00:00 IST on the 21st
		{time.Date(2026, 12, 21, 0, 0, 0, 0, ist), false},
		{time.Date(2027, 1, 1, 0, 0, 0, 0, ist), false},
	}
	for _, c := range cases {
		if got := publicDeepSeekWindowAt(c.at); got != c.want {
			t.Errorf("%v: got %v want %v", c.at, got, c.want)
		}
	}
}

func TestPublicActiveNeedsFoundryKey(t *testing.T) {
	old := config.FoundryAPIKey
	defer func() { config.FoundryAPIKey = old }()
	config.FoundryAPIKey = ""
	if publicDeepSeekActive() {
		t.Fatal("active without FOUNDRY_API_KEY")
	}
	config.FoundryAPIKey = "k"
	config.FoundryDeepSeekModel = "m"
	if got, want := publicDeepSeekActive(), publicDeepSeekWindowAt(time.Now()); got != want {
		t.Fatalf("active=%v, window=%v", got, want)
	}
}

type clock struct{ t time.Time }

func (c *clock) now() time.Time      { return c.t }
func (c *clock) add(d time.Duration) { c.t = c.t.Add(d) }
func newClock() *clock               { return &clock{time.Date(2026, 12, 12, 10, 0, 0, 0, ist)} }
func testLimiter(c *clock) *slidingLimiter {
	l := newSlidingLimiter(20, 60*time.Second)
	l.now = c.now
	return l
}

func TestGlobalLimiterSlidingWindow(t *testing.T) {
	c := newClock()
	l := testLimiter(c)
	for i := 0; i < 20; i++ {
		if ok, _ := l.Take(); !ok {
			t.Fatalf("request %d refused", i+1)
		}
		c.add(time.Second) // spread over 20s
	}
	ok, wait := l.Take()
	if ok {
		t.Fatal("21st request in the window was allowed")
	}
	// first hit was 20s ago, so it frees in 40s
	if wait != 40*time.Second {
		t.Fatalf("wait = %v, want 40s", wait)
	}
	c.add(39 * time.Second)
	if ok, _ := l.Take(); ok {
		t.Fatal("allowed before the oldest hit expired")
	}
	c.add(time.Second)
	if ok, _ := l.Take(); !ok {
		t.Fatal("refused after the oldest hit expired")
	}
	if ok, _ := l.Take(); ok {
		t.Fatal("window should be full again (only one slot freed)")
	}
	if l.Remaining() != 0 {
		t.Fatalf("remaining = %d", l.Remaining())
	}
}

// A tool loop takes one slot per model call, so five 4-call prompts exhaust 20.
func TestGlobalLimiterCountsToolCallTurns(t *testing.T) {
	c := newClock()
	l := testLimiter(c)
	for prompt := 0; prompt < 5; prompt++ {
		for step := 0; step < 4; step++ {
			if ok, _ := l.Take(); !ok {
				t.Fatalf("prompt %d step %d refused", prompt, step)
			}
		}
	}
	if ok, wait := l.Take(); ok || wait <= 0 || wait > 60*time.Second {
		t.Fatalf("ok=%v wait=%v", ok, wait)
	}
	if w := l.WaitFor(1); w != 60*time.Second {
		t.Fatalf("WaitFor(1) = %v", w)
	}
	c.add(61 * time.Second)
	if l.Remaining() != 20 || l.WaitFor(2) != 0 {
		t.Fatal("window did not clear")
	}
}

func TestLimiterWaitFor(t *testing.T) {
	c := newClock()
	l := testLimiter(c)
	for i := 0; i < 19; i++ {
		l.Take()
		c.add(time.Second)
	}
	if l.WaitFor(1) != 0 {
		t.Fatal("one slot should be free")
	}
	if w := l.WaitFor(2); w != 41*time.Second { // oldest hit is 19s old
		t.Fatalf("WaitFor(2) = %v", w)
	}
}

func TestLimiterConcurrent(t *testing.T) {
	l := newSlidingLimiter(20, time.Minute)
	var wg sync.WaitGroup
	var mu sync.Mutex
	got := 0
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := l.Take(); ok {
				mu.Lock()
				got++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if got != 20 {
		t.Fatalf("granted %d, want 20", got)
	}
}

func TestFoundryTakeOnlyGatesDeepSeek(t *testing.T) {
	old := deepseekLimiter
	defer func() { deepseekLimiter = old }()
	deepseekLimiter = newSlidingLimiter(2, time.Minute)
	ds := &oaBackend{Key: ProviderDeepSeek}
	for i := 0; i < 2; i++ {
		if err := foundryTake(ds); err != nil {
			t.Fatal(err)
		}
	}
	err := foundryTake(ds)
	var busy *errFoundryBusy
	if !errors.As(err, &busy) {
		t.Fatalf("want busy error, got %v", err)
	}
	if txt, ok := foundryErrText(err); !ok || txt == "" {
		t.Fatal("no polite message")
	}
	if err := foundryTake(&oaBackend{Key: ProviderKimi}); err != nil {
		t.Fatalf("kimi gated: %v", err)
	}
	if err := foundryTake(subqBackend()); err != nil {
		t.Fatalf("subq gated: %v", err)
	}
}

func testGuard(c *clock) *spamGuard {
	g := newSpamGuard()
	g.now = c.now
	return g
}

func TestGuardInflightLock(t *testing.T) {
	c := newClock()
	g := testGuard(c)
	if d := g.Begin(1, "hello"); !d.OK {
		t.Fatal("first request refused")
	}
	c.add(20 * time.Second)
	if d := g.Begin(1, "another"); d.OK || d.Notice == "" {
		t.Fatalf("overlapping request: %+v", d)
	}
	if d := g.Begin(2, "other user"); !d.OK {
		t.Fatal("another user must not be blocked")
	}
	g.End(1)
	c.add(time.Second)
	if d := g.Begin(1, "again"); !d.OK {
		t.Fatalf("after End: %+v", d)
	}
}

func TestGuardCooldown(t *testing.T) {
	c := newClock()
	g := testGuard(c)
	g.Begin(1, "a")
	g.End(1)
	c.add(3 * time.Second)
	if d := g.Begin(1, "b"); d.OK {
		t.Fatal("cooldown not enforced")
	}
	c.add(6 * time.Second) // 9s since the first start
	if d := g.Begin(1, "c"); !d.OK {
		t.Fatalf("after cooldown: %+v", d)
	}
}

func TestGuardPerMinuteCap(t *testing.T) {
	c := newClock()
	g := testGuard(c)
	for i := 0; i < 4; i++ {
		if d := g.Begin(1, string(rune('a'+i))); !d.OK {
			t.Fatalf("request %d refused: %+v", i+1, d)
		}
		g.End(1)
		c.add(9 * time.Second) // 9s apart: 0, 9, 18, 27
	}
	if d := g.Begin(1, "e"); d.OK { // t=36s, 5th in the minute
		t.Fatal("5th request in a minute allowed")
	}
	c.add(25 * time.Second) // t=61s, first start has expired
	if d := g.Begin(1, "f"); !d.OK {
		t.Fatalf("after window: %+v", d)
	}
}

func TestGuardDuplicatePrompt(t *testing.T) {
	c := newClock()
	g := testGuard(c)
	g.Begin(1, "What is Go?")
	g.End(1)
	c.add(10 * time.Second)
	if d := g.Begin(1, "  what is   GO? "); d.OK {
		t.Fatal("duplicate prompt allowed")
	}
	c.add(60 * time.Second)
	if d := g.Begin(1, "what is go?"); !d.OK {
		t.Fatalf("duplicate after a minute: %+v", d)
	}
}

func TestGuardEscalatesToBlock(t *testing.T) {
	c := newClock()
	g := testGuard(c)
	g.Begin(1, "q")
	// three violations within a minute: notice, silent, block notice
	d1 := g.Begin(1, "q1")
	c.add(time.Second)
	d2 := g.Begin(1, "q2")
	c.add(time.Second)
	d3 := g.Begin(1, "q3")
	if d1.OK || d1.Notice == "" {
		t.Fatalf("d1 %+v", d1)
	}
	if d2.OK || d2.Notice != "" {
		t.Fatalf("d2 should be silent: %+v", d2)
	}
	if d3.OK || d3.Notice == "" {
		t.Fatalf("d3 should announce the block: %+v", d3)
	}
	g.End(1)
	// blocked: everything dropped silently, even a legitimate request
	c.add(2 * time.Minute)
	if d := g.Begin(1, "legit"); d.OK || d.Notice != "" {
		t.Fatalf("during block: %+v", d)
	}
	c.add(3*time.Minute + time.Second) // past 5 minutes from the block
	if d := g.Begin(1, "legit again"); !d.OK {
		t.Fatalf("after block: %+v", d)
	}
}

func TestGuardStrikesExpire(t *testing.T) {
	c := newClock()
	g := testGuard(c)
	g.Begin(1, "q") // inflight
	g.Begin(1, "x") // strike 1
	c.add(61 * time.Second)
	g.Begin(1, "y") // strike 1 again, the old one expired
	c.add(time.Second)
	if d := g.Begin(1, "z"); d.OK || d.Notice != "" {
		t.Fatalf("second strike must be silent, not a block: %+v", d)
	}
	g.End(1)
	c.add(10 * time.Second)
	if d := g.Begin(1, "ok"); !d.OK {
		t.Fatalf("should not be blocked: %+v", d)
	}
}

func TestGuardAbortRefunds(t *testing.T) {
	c := newClock()
	g := testGuard(c)
	g.Begin(1, "q")
	g.Abort(1)
	if d := g.Begin(1, "q"); !d.OK {
		t.Fatalf("abort did not refund the slot: %+v", d)
	}
}

func TestPolicyPublicVsAllowed(t *testing.T) {
	old := config.FoundryAPIKey
	defer func() { config.FoundryAPIKey = old }()
	config.FoundryAPIKey = "k"
	ds := foundryBackend(ProviderDeepSeek)

	// admin is allowlisted: unchanged
	adm := foundryPolicy(ds, 1, adminUserID, true)
	if adm.public || adm.steps != maxToolSteps || len(adm.tools(0)) == 0 || !adm.allow("run_code") {
		t.Fatalf("admin policy: %+v", adm)
	}
	// stranger on DeepSeek: capped and restricted
	pub := foundryPolicy(ds, 777, 424242, true)
	if !pub.public || pub.steps != publicMaxSteps {
		t.Fatalf("public policy: %+v", pub)
	}
	if pub.allow("run_code") || pub.allow("send_to_chat") || pub.allow("memory_manager") || pub.allow("browser") || !pub.allow("web_search") {
		t.Fatal("public tool allowlist wrong")
	}
	if n := len(pub.tools(0)); n != 1 {
		t.Fatalf("public tools = %d", n)
	}
	if pub.tools(publicMaxSteps-1) != nil {
		t.Fatal("last public step must not offer tools")
	}
	// strangers are only restricted on DeepSeek (they cannot reach other providers anyway)
	if p := foundryPolicy(foundryBackend(ProviderKimi), 777, 424242, true); p.public {
		t.Fatal("kimi policy should be unchanged")
	}
}
