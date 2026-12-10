package aichat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/amarnathcjd/gogram/telegram"
	"google.golang.org/genai"

	"zeno/config"
	"zeno/connectors"
	"zeno/db"
)

// Prompt caching works on prefixes: a request is cheap only when it starts
// with the same bytes as an earlier one. So for each chat and provider we
// keep a transcript, and every request sends that transcript plus whatever
// is new. Nothing already sent is ever rewritten:
//
//   - the window does not slide. It keeps its first message while warm.
//   - an edited or deleted message stays as first sent; a <system_event>
//     appended at the end says what changed.
//   - the memories block is frozen; a change is announced on the current turn.
//   - known chats, the user's connector and browser tabs are not in the
//     system prompt (which is now identical for everyone). They are sent in
//     the conversation, and again only when they change.
//   - what the model did in a turn (tool calls, results, its reply) is stored
//     exactly as it was sent, not rebuilt from Telegram and the database.
//
// A transcript is dropped, and the next request starts again from the fixed
// window, once it is idle longer than the cache is likely to live, too old,
// or too long. It lives in memory, so a restart also starts cold.

const (
	// historyWindow is how far back a cold request reaches.
	historyWindow = 50
	// windowMaxSpan and windowMaxItems cap how far a warm transcript may grow.
	windowMaxSpan  = 250
	windowMaxItems = 600
	// windowMaxAge keeps attached files inside the bucket's 24h lifetime:
	// an upload is reused for up to 20h, so 20h + 3h stays under it.
	windowMaxAge = 3 * time.Hour
	// blobCacheMax bounds the attachments a transcript keeps decoded.
	blobCacheMax = 48 << 20
)

// windowTTL is how long a prompt prefix is assumed to stay cached after the
// last request. Override with CACHE_WINDOW_TTL (minutes).
var windowTTL = func() time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("CACHE_WINDOW_TTL"))); err == nil && n > 0 {
		return time.Duration(n) * time.Minute
	}
	return 30 * time.Minute
}()

type seenMsg struct {
	text    string // text when it entered the transcript, to spot edits
	user    string
	own     bool // this provider's own reply; its content is already in the transcript
	deleted bool
}

type transcript struct {
	mu       sync.Mutex
	key      string
	anchor   int32
	born     time.Time
	contents []*genai.Content
	// used (unix nanos) and items mirror the state transcriptFor needs, so it
	// never waits on mu while another request is building this chat.
	used  atomic.Int64
	items atomic.Int32

	mem     string // memories block sent first, frozen
	hasMem  bool
	memTold string // last changed memories the model was told about

	seen  map[int32]*seenMsg
	tools map[int32]int     // msg id -> tool calls already in contents
	told  map[string]string // context block -> value last sent
	peers map[int64]string  // known chats already sent, id -> kind+title

	blobs    map[string]string // gs:// uri -> data URL, for providers that take inline files
	blobSize int

	lastBody []byte // previous request as sent, to check the prefix really is stable
}

var (
	transcripts   = map[string]*transcript{}
	transcriptsMu sync.Mutex
)

// transcriptFor returns the warm transcript for this chat, or a fresh one
// anchored at the fixed window before currentMsgID.
func transcriptFor(provider string, chatID int64, currentMsgID int32) *transcript {
	// A cache belongs to one model, and Gemini's thought signatures are not
	// valid on another, so a model switch starts a new transcript.
	model := config.SubqModel
	if fm := foundryModel(provider); fm != "" { // foundry (temporary)
		model = fm
	}
	if provider == ProviderGemini {
		model = db.GetRuntimeModel("default", config.DefaultModel)
	}
	key := fmt.Sprintf("%s:%s:%d", provider, model, chatID)
	transcriptsMu.Lock()
	defer transcriptsMu.Unlock()

	now := time.Now()
	for k, t := range transcripts {
		if now.Sub(time.Unix(0, t.used.Load())) > windowTTL {
			delete(transcripts, k)
		}
	}
	if t := transcripts[key]; t != nil && t.warm(currentMsgID, now) {
		return t
	}
	anchor := currentMsgID - int32(historyWindow+5)
	if anchor < 1 {
		anchor = 1
	}
	t := &transcript{
		key: key, anchor: anchor, born: now,
		seen: map[int32]*seenMsg{}, tools: map[int32]int{}, told: map[string]string{},
		peers: map[int64]string{}, blobs: map[string]string{},
	}
	t.used.Store(now.UnixNano())
	transcripts[key] = t
	return t
}

func (t *transcript) warm(currentMsgID int32, now time.Time) bool {
	return now.Sub(time.Unix(0, t.used.Load())) < windowTTL &&
		now.Sub(t.born) < windowMaxAge &&
		currentMsgID >= t.anchor &&
		currentMsgID-t.anchor <= windowMaxSpan &&
		t.items.Load() <= windowMaxItems
}

// touch records the transcript's size and use time. Call with mu held.
func (t *transcript) touch() {
	t.items.Store(int32(len(t.contents)))
	t.used.Store(time.Now().UnixNano())
}

// turnLog collects what one turn adds after the transcript was read.
type turnLog struct {
	added []*genai.Content
	calls int
}

func (l *turnLog) add(c ...*genai.Content) {
	if l != nil {
		l.added = append(l.added, c...)
	}
}

func (l *turnLog) called(n int) {
	if l != nil {
		l.calls += n
	}
}

// commit appends a finished turn. replyID is the bot message that carries the
// reply (0 when none was kept); it is marked as already represented.
func (t *transcript) commit(msgID, replyID int32, l *turnLog) {
	if t == nil || l == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.contents = append(t.contents, l.added...)
	t.tools[msgID] += l.calls
	if replyID != 0 {
		t.seen[replyID] = &seenMsg{own: true}
	}
	t.touch()
}

// prefixReport says how much of body repeats the previous request for this
// chat. A cache can only hit on that shared part, so anything short of the
// whole previous request points at a spot where the prompt was rewritten.
// With a directory at /tmp/subq-debug the full request is saved there too.
func (t *transcript) prefixReport(messages any, full []byte) string {
	if t == nil {
		return ""
	}
	// Compare the messages alone: in the full body the tool list follows them.
	body, _ := json.Marshal(messages)
	t.mu.Lock()
	prev := t.lastBody
	t.lastBody = body
	t.mu.Unlock()

	if st, err := os.Stat("/tmp/subq-debug"); err == nil && st.IsDir() {
		_ = os.WriteFile(fmt.Sprintf("/tmp/subq-debug/%d.json", time.Now().UnixNano()), full, 0o600)
	}
	if prev == nil {
		return fmt.Sprintf("(%d bytes, first request of this transcript)", len(body))
	}
	n := 0
	for n < len(prev) && n < len(body) && prev[n] == body[n] {
		n++
	}
	// The previous list ends with its closing bracket, where the new one continues.
	if len(prev)-n <= 1 {
		return fmt.Sprintf("(%d bytes, prefix stable: %d of previous %d reused)", len(body), n, len(prev))
	}
	at := func(b []byte) string {
		end := n + 90
		if end > len(b) {
			end = len(b)
		}
		start := n - 60
		if start < 0 {
			start = 0
		}
		return string(b[start:n]) + "⟦" + string(b[n:end])
	}
	return fmt.Sprintf("(%d bytes, PREFIX BROKE at byte %d of previous %d)\n  was: %q\n  now: %q", len(body), n, len(prev), at(prev), at(body))
}

func userText(s string) *genai.Content {
	return &genai.Content{Role: genai.RoleUser, Parts: []*genai.Part{{Text: s}}}
}

// dataURL returns the object as a data: URL, remembering it for the life of
// the transcript so a replayed image is not downloaded on every request.
func (t *transcript) dataURL(ctx context.Context, uri, mime string, max int64) (string, error) {
	if t != nil {
		t.mu.Lock()
		v, ok := t.blobs[uri]
		t.mu.Unlock()
		if ok {
			return v, nil
		}
	}
	data, err := gcsDownload(ctx, uri, max)
	if err != nil {
		return "", err
	}
	v := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)
	if t != nil {
		t.mu.Lock()
		if t.blobSize+len(v) <= blobCacheMax {
			t.blobs[uri] = v
			t.blobSize += len(v)
		}
		t.mu.Unlock()
	}
	return v, nil
}

// contextNotes returns the context blocks that are new or changed since they
// were last sent in this transcript. Call with t.mu held.
func (t *transcript) contextNotes(private bool, chatID, userID int64) []string {
	var notes []string

	peers := knownPeers()
	var fresh []knownPeer
	for _, p := range peers {
		sig := p.Kind + "|" + p.Title
		if t.peers[p.ID] != sig {
			fresh = append(fresh, p)
			t.peers[p.ID] = sig
		}
	}
	if len(fresh) > 0 {
		if len(fresh) == len(peers) {
			notes = append(notes, renderKnownChats(peers, knownChatsIntro))
		} else {
			// Their order shifts with every message, so only new or renamed chats count as a change.
			notes = append(notes, renderKnownChats(fresh, "New or renamed chats, in addition to the earlier list.\n"))
		}
	}

	tell := func(key, val string) {
		val = strings.TrimSpace(val)
		if val != "" && t.told[key] != val {
			t.told[key] = val
			notes = append(notes, val)
		}
	}
	tell(fmt.Sprintf("connector:%d", userID), connectors.PromptNote(userID))
	scope := "chat"
	if private {
		scope = fmt.Sprintf("user:%d", userID)
	}
	tell("browser:"+scope, browserStateNote(private, chatID, userID))
	return notes
}

// toolBlock turns saved tool calls into the model/user pair Gemini expects.
// Gemini rejects a replayed call that has no thought signature, so for it an
// unsigned batch (made by another provider) is left out.
func toolBlock(calls []SavedToolCall, keepUnsigned bool) []*genai.Content {
	if len(calls) == 0 || (!keepUnsigned && calls[0].ThoughtSignature == "") {
		return nil
	}
	var modelParts, userParts []*genai.Part
	for _, tc := range calls {
		var args map[string]any
		_ = json.Unmarshal([]byte(tc.Args), &args)
		var sig []byte
		if tc.ThoughtSignature != "" {
			sig, _ = base64.StdEncoding.DecodeString(tc.ThoughtSignature)
		}
		modelParts = append(modelParts, &genai.Part{
			FunctionCall:     &genai.FunctionCall{Name: tc.Name, Args: args},
			ThoughtSignature: sig,
		})
		var resp map[string]any
		_ = json.Unmarshal([]byte(tc.Response), &resp)
		userParts = append(userParts, &genai.Part{
			FunctionResponse: &genai.FunctionResponse{Name: tc.Name, Response: resp},
		})
	}
	return []*genai.Content{
		{Role: genai.RoleModel, Parts: modelParts},
		{Role: genai.RoleUser, Parts: userParts},
	}
}

func loadToolHistory(ctx context.Context, chatID int64, first, last int32) map[int32][]SavedToolCall {
	out := map[int32][]SavedToolCall{}
	if db.Pool == nil {
		return out
	}
	rows, err := db.Pool.Query(ctx, `
		SELECT msg_id, tool_calls FROM tool_history
		WHERE chat_id = $1 AND msg_id BETWEEN $2 AND $3`, chatID, first, last)
	if err != nil {
		log.Printf("[DB] Error loading tool history: %v", err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var id int32
		var raw []byte
		if rows.Scan(&id, &raw) != nil {
			continue
		}
		var calls []SavedToolCall
		if json.Unmarshal(raw, &calls) == nil && len(calls) > 0 {
			out[id] = calls
		}
	}
	return out
}

func memoriesBlock(ctx context.Context, history []telegram.NewMessage) string {
	var userIDs []int64
	names := map[int64]string{}
	for i := range history {
		uID := history[i].SenderID()
		if uID == 0 || uID == botUserID {
			continue
		}
		if _, ok := names[uID]; !ok {
			names[uID] = getSenderFromMessage(&history[i])
			userIDs = append(userIDs, uID)
		}
	}
	mems, err := getMemoriesForUsers(ctx, userIDs)
	if err != nil {
		log.Printf("[DB] Error loading memories: %v", err)
		return ""
	}
	// Order of first appearance, never map order: the block must read the same every time.
	var b strings.Builder
	for _, uID := range userIDs {
		if len(mems[uID]) == 0 {
			continue
		}
		fmt.Fprintf(&b, "  <user_memories userid=%q user=%q>\n", fmt.Sprintf("%d", uID), names[uID])
		for _, mem := range mems[uID] {
			fmt.Fprintf(&b, "    <memory index=%d>%s</memory>\n", mem.Index, mem.Text)
		}
		b.WriteString("  </user_memories>\n")
	}
	return b.String()
}

const memoriesChangedNote = "<system_event>Saved memories changed after the <memories> block at the top was loaded. That block is now out of date. Call memory_manager with action=list and the userid to read the current ones before relying on them.</system_event>"

// buildDynamicTurns returns the conversation to send for m: the chat's
// transcript, extended with everything that happened since the last request.
// The caller hands what its turn produces to transcript.commit.
func buildDynamicTurns(ctx context.Context, m *telegram.NewMessage, query string, provider string, prog *progress) ([]*genai.Content, *transcript, error) {
	chatID := m.ChatID()
	keepUnsigned := provider != ProviderGemini

	t := transcriptFor(provider, chatID, m.ID)
	t.mu.Lock()
	defer t.mu.Unlock()
	cold := len(t.seen) == 0

	prog.step("Loading chat")
	history, present, complete := fetchWindow(chatID, m.ID, t.anchor)
	history = append(history, *m)
	present[m.ID] = true

	var notes []string
	liveMem := memoriesBlock(ctx, history)
	switch {
	case !t.hasMem:
		t.mem, t.hasMem, t.memTold = liveMem, true, liveMem
	case liveMem != t.memTold:
		t.memTold = liveMem
		notes = append(notes, memoriesChangedNote)
	}
	notes = append(notes, t.contextNotes(m.IsPrivate(), chatID, m.SenderID())...)
	flushNotes := func() {
		if len(notes) > 0 {
			t.contents = append(t.contents, userText(strings.Join(notes, "\n\n")))
			notes = nil
		}
	}

	toolHist := loadToolHistory(ctx, chatID, t.anchor, m.ID)
	addTools := func(id int32) {
		calls := toolHist[id]
		if n := t.tools[id]; len(calls) > n {
			t.contents = append(t.contents, toolBlock(calls[n:], keepUnsigned)...)
			t.tools[id] = len(calls)
		}
	}

	for i := range history {
		msg := &history[i]
		isBot := msg.SenderID() == botUserID
		isCurrent := msg.ID == m.ID
		raw := msg.Text()
		if isBot {
			raw = stripStatusNoise(raw)
			if raw == "" || isJunkBotMessage(raw) {
				// Placeholders and failures. If one turns into a real reply later it is added then.
				continue
			}
		}

		chatName := "PrivateChat"
		if _, title, _ := chatLabel(msg); title != "" {
			chatName = title
		}
		sender, senderID := getSenderFromMessage(msg), msg.SenderID()
		if isBot {
			sender, senderID = "ZenoBot", botUserID
		}
		when := time.Unix(int64(msg.Date()), 0)

		if s := t.seen[msg.ID]; s != nil {
			if !s.own && !isCurrent && s.text != raw {
				s.text = raw
				t.contents = append(t.contents, userText(fmt.Sprintf(
					"<system_event>Message %d from %s was edited after you first saw it. The earlier copy above is outdated. It now reads:\n%s</system_event>",
					msg.ID, sender, formatXMLMessage(raw, sender, senderID, chatID, chatName, msg.ID, when))))
			}
			addTools(msg.ID)
			continue
		}

		msgText := raw
		if isCurrent && query != "" {
			msgText = query
		}
		var mediaParts []*genai.Part
		if !isBot && msg.Media() != nil {
			note, parts := fileContext(ctx, msg, isCurrent, prog)
			if note != "" {
				msgText = note + "\n" + msgText
			}
			mediaParts = append(mediaParts, parts...)
		}
		if isCurrent {
			if id := m.ReplyToMsgID(); id != 0 {
				rNote, rParts := replyContext(ctx, chatID, id, prog)
				if rNote != "" {
					msgText = rNote + "\n" + msgText
				}
				mediaParts = append(mediaParts, rParts...)
			}
			flushNotes()
		}

		role := string(genai.RoleUser)
		if isBot {
			role = genai.RoleModel
		}
		parts := []*genai.Part{{Text: formatXMLMessage(msgText, sender, senderID, chatID, chatName, msg.ID, when)}}
		t.contents = append(t.contents, &genai.Content{Role: role, Parts: append(parts, mediaParts...)})
		t.seen[msg.ID] = &seenMsg{text: raw, user: sender}
		addTools(msg.ID)
	}
	// A continuation turn answers a message that is already in the transcript.
	flushNotes()

	// A failed fetch looks the same as a deleted message, so only trust a full one.
	if complete {
		var gone []int32
		for id, s := range t.seen {
			if !s.own && !s.deleted && id >= t.anchor && id < m.ID && !present[id] {
				gone = append(gone, id)
			}
		}
		sort.Slice(gone, func(i, j int) bool { return gone[i] < gone[j] })
		for _, id := range gone {
			t.seen[id].deleted = true
			t.contents = append(t.contents, userText(fmt.Sprintf(
				"<system_event>Message %d from %s was deleted by its sender or an admin. Treat it as withdrawn.</system_event>", id, t.seen[id].user)))
		}
	}

	t.touch()
	log.Printf("[AiChat] transcript %s: from msg %d, %d items, cold=%v", t.key, t.anchor, len(t.contents), cold)

	out := make([]*genai.Content, 0, len(t.contents)+1)
	if t.mem != "" {
		out = append(out, userText("<memories>\n"+t.mem+"</memories>"))
	}
	return append(out, t.contents...), t, nil
}
