package aichat

import (
	"errors"
	"fmt"
	"log"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/amarnathcjd/gogram/telegram"
)

// TEMPORARY: until the end of 20 Dec 2026 (IST) anyone who is not on /allowai
// may use /ask, but only with DeepSeek (no picker). Azure caps the DeepSeek
// deployment at 20 requests/min, and every tool round trip is a request, so
// all DeepSeek calls pass one global sliding-window limiter and public users
// get per-user spam protection and a smaller tool budget.
// To remove: delete this file, its test, and the "foundry (temporary)" hooks
// (grep -rn foundry modules). After the cutoff it switches itself off.

const (
	deepseekRPM          = 20
	deepseekWindow       = 60 * time.Second
	deepseekWindowMargin = time.Second // network jitter: stay slightly under Azure's window

	publicCooldown     = 8 * time.Second
	publicPerMinuteCap = 4
	publicSpamStrikes  = 3 // violations within a minute that trigger a block
	publicBlockFor     = 5 * time.Minute
	publicWindow       = time.Minute
	publicMaxSteps     = 4 // model calls per prompt: up to 3 tool rounds + the answer
	publicMinBudget    = 2 // public prompts start only if this many global requests are free
)

// publicDeepSeekUntil is the first instant the promo is over (21 Dec 00:00 IST),
// i.e. it stays on through 20 Dec 23:59:59 IST.
var publicDeepSeekUntil = time.Date(2026, time.December, 21, 0, 0, 0, 0, time.FixedZone("IST", 5*3600+30*60))

func publicDeepSeekWindowAt(t time.Time) bool { return t.Before(publicDeepSeekUntil) }

// publicDeepSeekActive reports whether non-/allowai users may use DeepSeek now.
func publicDeepSeekActive() bool {
	return foundryBackend(ProviderDeepSeek) != nil && publicDeepSeekWindowAt(time.Now())
}

// ---- global DeepSeek limiter ----------------------------------------------

type slidingLimiter struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	hits   []time.Time
	now    func() time.Time
}

func newSlidingLimiter(max int, window time.Duration) *slidingLimiter {
	return &slidingLimiter{max: max, window: window, now: time.Now}
}

func (l *slidingLimiter) prune(now time.Time) {
	i := 0
	for i < len(l.hits) && !l.hits[i].After(now.Add(-l.window)) {
		i++
	}
	l.hits = l.hits[i:]
}

// Take consumes one request. When the window is full it consumes nothing and
// returns how long until a slot frees up.
func (l *slidingLimiter) Take() (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.prune(now)
	if len(l.hits) >= l.max {
		return false, l.hits[0].Add(l.window).Sub(now)
	}
	l.hits = append(l.hits, now)
	return true, 0
}

// Remaining is how many requests are free right now.
func (l *slidingLimiter) Remaining() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.prune(l.now())
	return l.max - len(l.hits)
}

// WaitFor is how long until n requests are free (0 if they already are).
func (l *slidingLimiter) WaitFor(n int) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	l.prune(now)
	if l.max-len(l.hits) >= n {
		return 0
	}
	idx := len(l.hits) - (l.max - n) - 1
	if idx < 0 || idx >= len(l.hits) {
		return 0
	}
	return l.hits[idx].Add(l.window).Sub(now)
}

var deepseekLimiter = newSlidingLimiter(deepseekRPM, deepseekWindow+deepseekWindowMargin)

// errFoundryBusy means the shared DeepSeek budget is spent.
type errFoundryBusy struct{ wait time.Duration }

func (e *errFoundryBusy) Error() string { return "deepseek rate limit reached" }

func secs(d time.Duration) int {
	s := int(math.Ceil(d.Seconds()))
	if s < 1 {
		s = 1
	}
	return s
}

func (e *errFoundryBusy) message() string {
	return fmt.Sprintf("⏳ DeepSeek is at its shared limit of %d requests/min. Try again in ~%ds.", deepseekRPM, secs(e.wait))
}

// foundryTake is called before every upstream request (including tool-loop
// iterations and retries). Only DeepSeek has this cap.
func foundryTake(be *oaBackend) error {
	if be.Key != ProviderDeepSeek {
		return nil
	}
	if ok, wait := deepseekLimiter.Take(); !ok {
		return &errFoundryBusy{wait: wait}
	}
	return nil
}

// foundryErrText turns a rate-limit stop into a polite reply.
func foundryErrText(err error) (string, bool) {
	var busy *errFoundryBusy
	if errors.As(err, &busy) {
		return busy.message(), true
	}
	return "", false
}

// ---- per-turn policy (tool set and step cap) ---------------------------------

type publicPeer struct {
	chat, sender int64
	private      bool
}

func (p publicPeer) ChatID() int64   { return p.chat }
func (p publicPeer) SenderID() int64 { return p.sender }
func (p publicPeer) IsPrivate() bool { return p.private }

// publicTools is everything a non-/allowai user's DeepSeek turn may call.
// The rest (run_code, send_file, read_chat, send_to_chat, memory_manager,
// browser, ...) can touch files, other chats and accounts, so they stay
// behind /allowai.
var publicTools = map[string]bool{"web_search": true}

type loopPolicy struct {
	steps  int
	public bool
	all    []oaToolDef
	subset []oaToolDef
}

func (p *loopPolicy) tools(i int) []oaToolDef {
	switch {
	case !p.public:
		return p.all
	case i >= p.steps-1:
		return nil // last call must answer, not ask for more tools
	}
	return p.subset
}

func (p *loopPolicy) allow(name string) bool { return !p.public || publicTools[name] }

// foundryPolicy: DeepSeek turns of users who are not on /allowai get fewer
// tools and a hard cap on model calls; everyone else is unchanged.
func foundryPolicy(be *oaBackend, chatID, userID int64, private bool) *loopPolicy {
	p := &loopPolicy{steps: maxToolSteps, all: subqTools()}
	if be.Key == ProviderDeepSeek && !FilterAllowed(publicPeer{chatID, userID, private}) {
		p.public, p.steps = true, publicMaxSteps
		for _, t := range p.all {
			if publicTools[t.Function.Name] {
				p.subset = append(p.subset, t)
			}
		}
	}
	return p
}

// ---- per-user spam guard ---------------------------------------------------

type userSpam struct {
	inflight     bool
	starts       []time.Time
	strikes      []time.Time
	blockedUntil time.Time
	lastPrompt   string
	lastPromptAt time.Time
	lastSeen     time.Time
}

type spamDecision struct {
	OK     bool
	Notice string // empty means drop silently
}

type spamGuard struct {
	mu    sync.Mutex
	users map[int64]*userSpam
	now   func() time.Time
}

func newSpamGuard() *spamGuard {
	return &spamGuard{users: map[int64]*userSpam{}, now: time.Now}
}

func trimBefore(ts []time.Time, cut time.Time) []time.Time {
	i := 0
	for i < len(ts) && !ts[i].After(cut) {
		i++
	}
	return ts[i:]
}

func normPrompt(s string) string { return strings.ToLower(strings.Join(strings.Fields(s), " ")) }

func (g *spamGuard) get(id int64, now time.Time) *userSpam {
	if len(g.users) > 2000 {
		for k, u := range g.users {
			if !u.inflight && now.Sub(u.lastSeen) > 2*publicBlockFor && now.After(u.blockedUntil) {
				delete(g.users, k)
			}
		}
	}
	u := g.users[id]
	if u == nil {
		u = &userSpam{}
		g.users[id] = u
	}
	u.lastSeen = now
	return u
}

// strike records a violation. The first one in a minute gets a notice, the one
// that trips the block gets a notice, everything in between is dropped silently.
func (u *userSpam) strike(now time.Time, reason string, wait time.Duration) spamDecision {
	u.strikes = append(trimBefore(u.strikes, now.Add(-publicWindow)), now)
	if len(u.strikes) >= publicSpamStrikes {
		u.blockedUntil = now.Add(publicBlockFor)
		u.strikes = nil
		return spamDecision{Notice: fmt.Sprintf("🚫 Too many requests. You're paused for %d minutes.", int(publicBlockFor.Minutes()))}
	}
	if len(u.strikes) == 1 {
		return spamDecision{Notice: fmt.Sprintf("⏳ %s Try again in ~%ds.", reason, secs(wait))}
	}
	return spamDecision{}
}

// Begin decides whether this user's request may start. On OK the caller must
// call End when the turn finishes (or Abort if it never reached the model).
func (g *spamGuard) Begin(id int64, query string) spamDecision {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	u := g.get(id, now)
	if now.Before(u.blockedUntil) {
		return spamDecision{}
	}
	u.starts = trimBefore(u.starts, now.Add(-publicWindow))
	q := normPrompt(query)

	if u.inflight {
		return u.strike(now, "You already have a request running.", 10*time.Second)
	}
	if q != "" && q == u.lastPrompt && now.Sub(u.lastPromptAt) < publicWindow {
		return u.strike(now, "Same prompt again.", u.lastPromptAt.Add(publicWindow).Sub(now))
	}
	if n := len(u.starts); n > 0 {
		if wait := u.starts[n-1].Add(publicCooldown).Sub(now); wait > 0 {
			return u.strike(now, "Slow down.", wait)
		}
	}
	if len(u.starts) >= publicPerMinuteCap {
		return u.strike(now, fmt.Sprintf("Limit is %d requests per minute.", publicPerMinuteCap), u.starts[0].Add(publicWindow).Sub(now))
	}
	u.inflight = true
	u.starts = append(u.starts, now)
	u.lastPrompt, u.lastPromptAt = q, now
	return spamDecision{OK: true}
}

// End releases the in-flight lock.
func (g *spamGuard) End(id int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if u := g.users[id]; u != nil {
		u.inflight = false
	}
}

// Abort undoes a Begin whose request never reached the model.
func (g *spamGuard) Abort(id int64) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if u := g.users[id]; u != nil {
		u.inflight = false
		if n := len(u.starts); n > 0 {
			u.starts = u.starts[:n-1]
		}
		u.lastPrompt = ""
	}
}

var publicGuard = newSpamGuard()

// ---- entry point -----------------------------------------------------------

// publicAsk answers a trigger from a user who is not on /allowai, or does
// nothing when the promo is off. DeepSeek is chosen for them; no picker.
func publicAsk(m *telegram.NewMessage, query string) error {
	if !publicDeepSeekActive() {
		return nil
	}
	if strings.TrimSpace(query) == "" && m.ReplyToMsgID() == 0 && !m.IsMedia() {
		return nil
	}
	uid := m.SenderID()
	d := publicGuard.Begin(uid, query)
	if !d.OK {
		log.Printf("[AiChat] public deepseek: dropped user=%d notice=%t", uid, d.Notice != "")
		if d.Notice != "" {
			if _, err := m.Reply(d.Notice); err != nil {
				log.Printf("[AiChat] public notice failed: %v", err)
			}
		}
		return nil
	}
	defer publicGuard.End(uid)
	if wait := deepseekLimiter.WaitFor(publicMinBudget); wait > 0 {
		publicGuard.Abort(uid)
		busy := &errFoundryBusy{wait: wait}
		if _, err := m.Reply(busy.message()); err != nil {
			log.Printf("[AiChat] public busy notice failed: %v", err)
		}
		return nil
	}
	turnProviders.Store(fmt.Sprintf("%d:%d", m.ChatID(), m.ID), ProviderDeepSeek)
	log.Printf("[AiChat] public deepseek: user=%d chat=%d msg=%d", uid, m.ChatID(), m.ID)
	return runAITurn(m, query, "")
}
