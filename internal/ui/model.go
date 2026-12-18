// Package ui is the Bubble Tea model of the viewer.
package ui

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"github.com/kitagry/yourturn/internal/actions"
	"github.com/kitagry/yourturn/internal/render"
	"github.com/kitagry/yourturn/internal/reply"
	"github.com/kitagry/yourturn/internal/watch"
)

type Options struct {
	Path string
	// Open opens a URL in the browser.
	Open func(url string) error
	// Mouse captures the mouse at start: the wheel scrolls and a click
	// selects. Without it the terminal keeps the mouse, so text can be
	// selected and copied and OSC 8 links clicked. m toggles it.
	Mouse bool
	// Poll is the interval of the stat that backs up fsnotify.
	Poll time.Duration
	// Reply sends a reply to an item; nil turns replies off.
	// It returns the receipt the command gave, "" if none.
	Reply func(context.Context, reply.Reply) (string, error)
	// ReplyDelay is how long a reply waits, undoable, before it is sent.
	ReplyDelay time.Duration
	// SentFile keeps the sent marks across restarts; "" keeps them in
	// memory only.
	SentFile string
	// ReplyStatus is a file that whatever carries replies on appends events
	// to ("<receipt>\t<state>\t<RFC3339 time>"); the states are shown next
	// to the sent mark of the reply that has that receipt. "" shows none.
	ReplyStatus string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

type Model struct {
	path    string
	open    func(string) error
	mouse   bool
	poll    time.Duration
	changes <-chan struct{}

	doc     actions.Doc
	missing bool
	loadErr error
	modTime time.Time

	width, height int
	cursor        int
	// offset is the first body line on screen.
	offset   int
	expanded map[string]bool
	showDone bool
	help     bool
	// picking lists the links of the item when it has several, until one is
	// chosen.
	picking []string
	status  string

	replyFn    func(context.Context, reply.Reply) (string, error)
	replyDelay time.Duration
	sentFile   string
	// statusFile is the reply status file, events what it said last.
	statusFile    string
	statusChanges <-chan struct{}
	events        replyEvents
	// goneOnce holds the keys of sent items that the last read did not have.
	goneOnce map[string]bool
	now      func() time.Time
	// replies is the reply state of items, by item key.
	replies   map[string]replyState
	replySeq  int
	inputting bool
	input     textinput.Model
	inputKey  string
	// searching is set when the input is the search query, not a reply.
	searching bool
	// search is the last query; its matches are highlighted until esc.
	search string
	// quitArmed is set by a q that was held back by a pending reply.
	quitArmed bool

	// loadSeq numbers the reads started, appliedSeq is the newest applied.
	loadSeq, appliedSeq int
	// held is a read that came while a reply was typed or a link was being
	// picked; it is applied when that ends, so the list does not change
	// under the user.
	held *loadedMsg

	// cache holds lines() for cacheKey; gen counts changes to what is drawn
	// other than the fields in the key.
	gen      int
	cache    []line
	cacheKey linesKey
}

type linesKey struct {
	gen, width, cursor int
	showDone           bool
}

func New(opts Options) *Model {
	poll := opts.Poll
	if poll <= 0 {
		poll = 5 * time.Second
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	path := opts.Path
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	m := &Model{
		path:       path,
		open:       opts.Open,
		mouse:      opts.Mouse,
		poll:       poll,
		expanded:   map[string]bool{},
		replyFn:    opts.Reply,
		replyDelay: opts.ReplyDelay,
		sentFile:   opts.SentFile,
		statusFile: opts.ReplyStatus,
		events:     replyEvents{},
		goneOnce:   map[string]bool{},
		now:        now,
		replies:    map[string]replyState{},
		input:      textinput.New(),
	}
	if m.sentFile != "" {
		for k, e := range readSent(m.sentFile)[m.path] {
			// Expired marks are only dropped from the file on the next save.
			if now().Sub(e.At) <= sentTTL {
				m.replies[k] = replyState{state: stateSent, text: e.Text, at: e.At, receipt: e.Receipt, question: e.Question}
			}
		}
	}
	if m.statusFile != "" {
		m.events = readReplyStatus(m.statusFile)
	}
	return m
}

type replyStage int

const (
	statePending replyStage = iota
	stateSending
	stateSent
	stateFailed
)

// replyState is keyed by item key, which is the item's ID: only items with
// an ID can be replied to.
type replyState struct {
	state replyStage
	text  string
	// seq tells a delayed send or a result from those of an older reply to
	// the same item.
	seq int
	at  time.Time
	err string
	// receipt names the sent reply in the reply status file.
	receipt  string
	question string
	// prev is the sent or failed reply a pending one replaced, shown again
	// if it is undone.
	prev *replyState
}

type sendDueMsg struct {
	key string
	seq int
}

type replyDoneMsg struct {
	key     string
	seq     int
	receipt string
	err     error
}

type loadedMsg struct {
	doc     actions.Doc
	modTime time.Time
	missing bool
	err     error
	// seq orders reads: they run concurrently and may finish out of order.
	seq int
}

type changedMsg struct{}

// replyStatusChangedMsg says the reply status file may have changed.
type replyStatusChangedMsg struct{}

type openedMsg struct {
	url string
	err error
}

func (m *Model) Init() tea.Cmd {
	m.changes = watch.Watch(context.Background(), m.path, m.poll)
	if m.statusFile != "" {
		m.statusChanges = watch.Watch(context.Background(), m.statusFile, m.poll)
	}
	return tea.Batch(m.load(), m.waitChange(), m.waitReplyStatus())
}

func (m *Model) waitReplyStatus() tea.Cmd {
	if m.statusChanges == nil {
		return nil
	}
	ch := m.statusChanges
	return func() tea.Msg {
		<-ch
		return replyStatusChangedMsg{}
	}
}

func (m *Model) load() tea.Cmd {
	path := m.path
	m.loadSeq++
	seq := m.loadSeq
	return func() tea.Msg {
		b, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return loadedMsg{missing: true, seq: seq}
		}
		if err != nil {
			return loadedMsg{err: err, seq: seq}
		}
		var mod time.Time
		if fi, err := os.Stat(path); err == nil {
			mod = fi.ModTime()
		}
		return loadedMsg{doc: actions.Parse(string(b)), modTime: mod, seq: seq}
	}
}

func (m *Model) waitChange() tea.Cmd {
	if m.changes == nil {
		return nil
	}
	ch := m.changes
	return func() tea.Msg {
		<-ch
		return changedMsg{}
	}
}

type row struct {
	actions.Item
	reference bool
}

// Navigation distinguishes the two positions, but replies and expansion share the item key.
func (r row) position() string {
	if r.reference {
		return "🚧:" + r.Key()
	}
	return r.Key()
}

func blockerQuestion(it actions.Item) string {
	if it.ID != "" && (it.Mark == actions.Urgent || it.Mark == actions.Week || it.Mark == actions.Later) && strings.HasPrefix(it.Title, "🚧 ") {
		return it.Title
	}
	return ""
}

func (st replyState) previousQuestion(it actions.Item) bool {
	if q := blockerQuestion(it); q != "" {
		return st.question != q
	}
	return st.question != "" && strings.TrimPrefix(st.question, "🚧 ") != strings.TrimPrefix(it.Title, "🚧 ")
}

func (m *Model) visible() []row {
	var items, refs []row
	for _, it := range m.doc.Items {
		if m.showDone || it.Mark.Open() {
			items = append(items, row{Item: it})
		}
	}
	slices.SortStableFunc(items, func(a, b row) int { return int(a.Mark) - int(b.Mark) })
	for _, r := range items {
		q := blockerQuestion(r.Item)
		st := m.replies[r.Key()]
		if q != "" && (st.state != stateSent || st.question != q) {
			r.reference = true
			refs = append(refs, r)
		}
	}
	return append(refs, items...)
}

func (m *Model) preserveSelection() func() {
	before := len(m.visible())
	prev := m.selection()
	return func() {
		if len(m.visible()) == before {
			return
		}
		m.restoreSelection(prev)
		m.clampOffset()
		m.ensureVisible()
	}
}

func (m *Model) selection() row {
	items := m.visible()
	if m.cursor >= 0 && m.cursor < len(items) {
		return items[m.cursor]
	}
	return row{}
}

func (m *Model) restoreSelection(prev row) {
	items := m.visible()
	fallback := min(m.cursor, max(len(items)-1, 0))
	for i, r := range items {
		if r.Key() == prev.Key() {
			if r.reference == prev.reference {
				m.cursor = i
				return
			}
			fallback = i
		}
	}
	m.cursor = fallback
}

func (m *Model) current() (actions.Item, bool) {
	items := m.visible()
	if m.cursor < 0 || m.cursor >= len(items) {
		return actions.Item{}, false
	}
	return items[m.cursor].Item, true
}

func (m *Model) openCount() int {
	n := 0
	for _, it := range m.doc.Items {
		if it.Mark.Open() {
			n++
		}
	}
	return n
}

func (m *Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	model, cmd := m.update(msg)
	if m.held != nil && !m.inputting && m.picking == nil {
		held := *m.held
		m.held = nil
		m.applyLoad(held)
	}
	return model, cmd
}

func (m *Model) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.resizeInput()
		m.clampOffset()
	case loadedMsg:
		// A failed read only sets loadErr, which does not move the list, and
		// holding it could replace a good held read.
		if msg.err == nil && (m.inputting || m.picking != nil) {
			if m.held == nil || msg.seq >= m.held.seq {
				m.held = &msg
			}
			return m, nil
		}
		m.applyLoad(msg)
	case changedMsg:
		return m, tea.Batch(m.load(), m.waitChange())
	case replyStatusChangedMsg:
		m.events = readReplyStatus(m.statusFile)
		m.gen++
		return m, m.waitReplyStatus()
	case openedMsg:
		if msg.err != nil {
			m.status = "open failed: " + msg.err.Error()
		} else {
			m.status = "opened " + msg.url
		}
	case tea.KeyPressMsg:
		return m, m.handleKey(msg)
	case tea.PasteMsg:
		if m.inputting {
			var cmd tea.Cmd
			m.input, cmd = m.input.Update(msg)
			return m, cmd
		}
	case sendDueMsg:
		return m, m.dispatch(msg)
	case replyDoneMsg:
		m.finishReply(msg)
	case tea.MouseWheelMsg:
		switch msg.Button {
		case tea.MouseWheelUp:
			m.scroll(-3)
		case tea.MouseWheelDown:
			m.scroll(3)
		}
	case tea.MouseClickMsg:
		if msg.Button == tea.MouseLeft {
			return m, m.click(msg.Y)
		}
	}
	return m, nil
}

func (m *Model) applyLoad(msg loadedMsg) {
	if msg.seq < m.appliedSeq {
		return
	}
	if msg.err != nil {
		// Keep showing what was read last.
		m.loadErr = msg.err
		return
	}
	m.appliedSeq = msg.seq
	// A writer that truncates and then writes can be read in between. No
	// ACTIONS.md is empty, so keep what is shown; the write's own event
	// brings the rest.
	if !msg.missing && strings.TrimSpace(msg.doc.Raw) == "" && m.doc.Parsed {
		return
	}
	prev := m.selection()
	anchorKey, anchorDelta := m.anchor()
	m.gen++
	m.loadErr, m.missing = nil, msg.missing
	if msg.missing {
		m.doc = actions.Doc{}
		return
	}
	m.doc, m.modTime = msg.doc, msg.modTime
	m.dropDoneMarks()
	m.restoreSelection(prev)
	m.restoreAnchor(anchorKey, anchorDelta)
}

// dropDoneMarks forgets the sent marks of items that are checked off or gone:
// they are done, and the mark has nothing more to tell. Only replies with a
// receipt are dropped. Without one there is no status to follow, and the mark
// stays as it always did, until it expires.
func (m *Model) dropDoneMarks() {
	state := map[string]bool{} // key -> open
	for _, it := range m.doc.Items {
		state[it.Key()] = it.Mark.Open()
	}
	var done []string
	for k, st := range m.replies {
		if st.state != stateSent || st.receipt == "" {
			continue
		}
		open, present := state[k]
		switch {
		case open:
			delete(m.goneOnce, k)
		case present:
			done = append(done, k)
		case m.goneOnce[k]:
			done = append(done, k)
		default:
			// A read in the middle of a rewrite lacks items that are still
			// there: only a second read without it counts as gone.
			m.goneOnce[k] = true
		}
	}
	for _, k := range done {
		delete(m.replies, k)
		delete(m.goneOnce, k)
	}
	if len(done) == 0 || m.sentFile == "" {
		return
	}
	if err := forgetSent(m.sentFile, m.path, done, m.now()); err != nil {
		m.status = "could not clear the mark: " + err.Error()
	}
}

// anchor is where the screen is, as the item whose line is at its top and how
// many lines into that item (-1 for its group heading), so a reload that adds
// or removes lines elsewhere does not move what the user is reading.
func (m *Model) anchor() (string, int) {
	lines := m.lines()
	if m.offset >= len(lines) || lines[m.offset].key == "" {
		return "", 0
	}
	key := lines[m.offset].key
	return key, m.offset - m.itemStart(key)
}

func (m *Model) restoreAnchor(key string, delta int) {
	found := false
	if key != "" {
		if start := m.itemStart(key); start >= 0 {
			m.offset = start + delta
			found = true
		}
	}
	// ensureVisible does not clamp when there is no item, and the list may
	// have shrunk below the screen.
	m.clampOffset()
	// The anchor may be gone, or the cursor moved off screen because its
	// item went: then show the cursor.
	start, end := m.itemRange(m.cursor)
	if !found || end <= m.offset || start >= m.offset+m.bodyHeight() {
		m.ensureVisible()
	}
}

// itemStart is the first line of the item with key, -1 if it is not shown.
func (m *Model) itemStart(key string) int {
	for n, l := range m.lines() {
		if l.key == key && !l.heading {
			return n
		}
	}
	return -1
}

func (m *Model) handleKey(msg tea.KeyPressMsg) tea.Cmd {
	k := msg.String()
	if m.inputting {
		return m.handleInput(msg)
	}
	armed := m.quitArmed
	m.quitArmed = false
	if m.picking != nil {
		links := m.picking
		m.picking = nil
		if n, err := strconv.Atoi(k); err == nil && n >= 1 && n <= len(links) {
			return m.openURL(links[n-1])
		}
		return nil
	}
	if m.help {
		m.help = false
		if k != "q" && k != "ctrl+c" {
			return nil
		}
	}
	m.status = ""
	switch k {
	case "q", "ctrl+c":
		if !armed && m.hasUnsent() {
			m.quitArmed = true
			m.status = "a reply is not sent yet: q again to quit anyway"
			return nil
		}
		return tea.Quit
	case "m":
		m.mouse = !m.mouse
		if m.mouse {
			m.status = "mouse on: wheel scrolls, click selects (m to give it back to the terminal)"
		} else {
			m.status = "mouse off: the terminal selects text and opens links (m to capture)"
		}
	case "R":
		return m.startReply()
	case "/":
		m.inputting, m.searching = true, true
		m.input.Reset()
		m.input.Prompt = "/"
		m.resizeInput()
		return m.input.Focus()
	case "n":
		m.findMatch(1, false)
	case "N":
		m.findMatch(-1, false)
	case "esc":
		if m.search != "" {
			m.search = ""
			m.gen++
		}
	case "u":
		m.undoReply()
	case "?":
		m.help = true
	case "j", "down":
		m.down()
	case "k", "up":
		m.up()
	case "ctrl+d":
		m.scroll(m.bodyHeight() / 2)
	case "ctrl+u":
		m.scroll(-m.bodyHeight() / 2)
	case "pgdown", "ctrl+f":
		m.scroll(m.bodyHeight())
	case "pgup", "ctrl+b":
		m.scroll(-m.bodyHeight())
	case "g", "home":
		m.cursor, m.offset = 0, 0
	case "G", "end":
		m.cursor = max(len(m.visible())-1, 0)
		m.offset = len(m.lines())
		m.clampOffset()
		m.ensureVisible()
	case "enter", " ", "space", "tab":
		m.setExpanded(func(open bool) bool { return !open })
	case "l", "right":
		m.setExpanded(func(bool) bool { return true })
	case "h", "left":
		m.setExpanded(func(bool) bool { return false })
	case "E":
		for _, it := range m.visible() {
			m.expanded[it.Key()] = true
		}
		m.gen++
		m.ensureVisible()
	case "C":
		clear(m.expanded)
		m.gen++
		m.clampOffset()
		m.ensureVisible()
	case "a":
		m.showDone = !m.showDone
		m.cursor = min(m.cursor, max(len(m.visible())-1, 0))
		m.clampOffset()
		m.ensureVisible()
		if m.showDone {
			m.status = "showing done items"
		} else {
			m.status = "hiding done items"
		}
	case "o":
		it, ok := m.current()
		if !ok {
			return nil
		}
		links := itemLinks(it)
		switch len(links) {
		case 0:
			m.status = "no link in this item"
		case 1:
			return m.openURL(links[0])
		default:
			m.picking = links[:min(len(links), 9)]
		}
	case "y":
		it, ok := m.current()
		if !ok {
			return nil
		}
		prefix := it.ReplyPrefix()
		if prefix == "" {
			m.status = "this item has no number"
			return nil
		}
		m.status = fmt.Sprintf("copied %q", prefix)
		return tea.SetClipboard(prefix)
	case "r":
		return m.load()
	}
	return nil
}

func (m *Model) startReply() tea.Cmd {
	if m.replyFn == nil {
		m.status = "replies are off: set --reply-cmd or YOURTURN_REPLY_CMD"
		return nil
	}
	it, ok := m.current()
	if !ok {
		return nil
	}
	if it.ID == "" {
		m.status = "this item has no number to reply with"
		return nil
	}
	st, ok := m.replies[it.Key()]
	if ok && st.state == stateSending {
		// Replacing it would drop its result: a failure would go unseen and
		// a success unmarked.
		m.status = "a reply to " + it.ID + " is being sent: wait for it"
		return nil
	}
	m.inputting, m.searching, m.inputKey = true, false, it.Key()
	m.input.Reset()
	m.input.Prompt = "reply to " + it.ID + ": "
	m.resizeInput()
	if ok && st.state == stateFailed && !st.previousQuestion(it) {
		m.input.SetValue(st.text)
	}
	return m.input.Focus()
}

func (m *Model) resizeInput() {
	m.input.SetWidth(max(m.width-lipgloss.Width(m.input.Prompt)-1, 1))
}

func (m *Model) handleInput(msg tea.KeyPressMsg) tea.Cmd {
	switch msg.String() {
	case "esc", "ctrl+c":
		m.inputting = false
		m.input.Blur()
		return nil
	case "enter":
		m.inputting = false
		m.input.Blur()
		if m.searching {
			// Search what is on disk now, not the list from before the input.
			if m.held != nil && m.picking == nil {
				held := *m.held
				m.held = nil
				m.applyLoad(held)
			}
			// Like less and vim, an empty query repeats the last one.
			if q := m.input.Value(); q != "" {
				m.search = q
			}
			m.gen++
			m.findMatch(1, true)
			return nil
		}
		text := strings.TrimSpace(m.input.Value())
		if text == "" {
			return nil
		}
		return m.queueReply(m.inputKey, text)
	}
	var cmd tea.Cmd
	m.input, cmd = m.input.Update(msg)
	return cmd
}

// queueReply holds the reply for replyDelay, so it can be undone, then sends
// it.
func (m *Model) queueReply(key, text string) tea.Cmd {
	it, _ := m.current()
	defer m.preserveSelection()()
	m.replySeq++
	seq := m.replySeq
	st := replyState{state: statePending, question: blockerQuestion(it), text: text, seq: seq}
	if old, ok := m.replies[key]; ok && (old.state == stateSent || old.state == stateFailed) {
		st.prev = &old
	}
	m.replies[key] = st
	m.gen++
	due := sendDueMsg{key: key, seq: seq}
	if m.replyDelay <= 0 {
		return m.dispatch(due)
	}
	m.status = fmt.Sprintf("sending %q in %s: u to undo", key+" "+text, m.replyDelay)
	return tea.Tick(m.replyDelay, func(time.Time) tea.Msg { return due })
}

func (m *Model) dispatch(due sendDueMsg) tea.Cmd {
	st, ok := m.replies[due.key]
	if !ok || st.state != statePending || st.seq != due.seq {
		// Undone, or replaced by a newer reply.
		return nil
	}
	st.state, st.prev = stateSending, nil
	m.replies[due.key] = st
	m.gen++
	send, r := m.replyFn, reply.Reply{ID: due.key, Text: st.text, File: m.path}
	return func() tea.Msg {
		receipt, err := send(context.Background(), r)
		return replyDoneMsg{key: due.key, seq: due.seq, receipt: receipt, err: err}
	}
}

func (m *Model) finishReply(msg replyDoneMsg) {
	st, ok := m.replies[msg.key]
	if !ok || st.seq != msg.seq {
		return
	}
	defer m.preserveSelection()()
	m.gen++
	if msg.err != nil {
		st.state, st.err = stateFailed, msg.err.Error()
		m.replies[msg.key] = st
		m.status = "reply to " + msg.key + " failed: " + st.err
		return
	}
	st.state, st.at, st.receipt = stateSent, m.now(), msg.receipt
	m.replies[msg.key] = st
	m.status = fmt.Sprintf("sent %q", msg.key+" "+st.text)
	if m.sentFile != "" {
		if err := saveSent(m.sentFile, m.path, msg.key, sentEntry{Text: st.text, At: st.at, Receipt: st.receipt, Question: st.question}, st.at); err != nil {
			m.status += " (could not save the mark: " + err.Error() + ")"
		}
	}
}

// undoReply drops the latest reply still waiting out its delay, bringing
// back what the item showed before it.
func (m *Model) undoReply() {
	key, latest := "", 0
	for k, st := range m.replies {
		if st.state == statePending && st.seq > latest {
			key, latest = k, st.seq
		}
	}
	if key == "" {
		m.status = "no reply to undo"
		return
	}
	defer m.preserveSelection()()
	st := m.replies[key]
	if st.prev != nil {
		m.replies[key] = *st.prev
	} else {
		delete(m.replies, key)
	}
	m.gen++
	m.status = fmt.Sprintf("undid %q", key+" "+st.text)
}

func (m *Model) hasUnsent() bool {
	for _, st := range m.replies {
		if st.state == statePending || st.state == stateSending {
			return true
		}
	}
	return false
}

// matches tells whether the item's first line and its body contain the
// search query.
func (m *Model) matches(it actions.Item) (title, body bool) {
	_, title = render.Highlight(titleSegments(it), m.search)
	for _, b := range it.Body {
		_, _, rest := splitBody(b)
		if _, ok := render.Highlight(render.Inline(rest), m.search); ok {
			return title, true
		}
	}
	return title, false
}

// findMatch moves the cursor to the next visible item that matches the
// search, in direction dir, wrapping around. The current item counts only
// when from is set, as when a search is started. An item that matches only in
// its body is opened, so the match is seen.
func (m *Model) findMatch(dir int, from bool) {
	if m.search == "" {
		m.status = "no search yet: / to search"
		return
	}
	items := m.visible()
	var hits []int
	title := map[int]bool{}
	referenced := map[string]bool{}
	for i, it := range items {
		if referenced[it.ID] {
			continue
		}
		if it.reference {
			referenced[it.ID] = true
		}
		if t, b := m.matches(it.Item); t || b {
			hits = append(hits, i)
			title[i] = t
		}
	}
	if len(hits) == 0 {
		m.status = fmt.Sprintf("no match for %q", m.search)
		return
	}
	n := len(items)
	start := 1
	if from {
		start = 0
	}
	for step := start; step <= n; step++ {
		i := ((m.cursor+dir*step)%n + n) % n
		k := slices.Index(hits, i)
		if k < 0 {
			continue
		}
		wrapped := ""
		switch {
		case step > 0 && dir > 0 && i <= m.cursor:
			wrapped = " (wrapped to the top)"
		case step > 0 && dir < 0 && i >= m.cursor:
			wrapped = " (wrapped to the bottom)"
		}
		m.cursor = i
		if !title[i] {
			m.expanded[items[i].Key()] = true
		}
		m.gen++
		m.clampOffset()
		m.ensureVisible()
		m.status = fmt.Sprintf("/%s: %d of %d%s", m.search, k+1, len(hits), wrapped)
		return
	}
}

func (m *Model) openURL(url string) tea.Cmd {
	open := m.open
	if open == nil {
		return nil
	}
	return func() tea.Msg {
		return openedMsg{url: url, err: open(url)}
	}
}

func itemLinks(it actions.Item) []string {
	segs := render.Inline(it.Title)
	for _, l := range it.Body {
		segs = append(segs, render.Inline(l)...)
	}
	return render.Links(segs)
}

func (m *Model) setExpanded(f func(bool) bool) {
	it, ok := m.current()
	if !ok {
		return
	}
	m.gen++
	if f(m.expanded[it.Key()]) {
		m.expanded[it.Key()] = true
	} else {
		delete(m.expanded, it.Key())
	}
	m.clampOffset()
	m.ensureVisible()
}

// down moves to the next item, but first scrolls through the rest of an open
// item that runs below the screen, so no line is skipped.
func (m *Model) down() {
	if len(m.visible()) == 0 {
		// Nothing to select (e.g. a file shown raw): move the screen instead.
		m.scroll(1)
		return
	}
	_, end := m.itemRange(m.cursor)
	if end > m.offset+m.bodyHeight() {
		m.offset++
		return
	}
	if m.cursor < len(m.visible())-1 {
		m.cursor++
		m.ensureVisible()
	}
}

func (m *Model) up() {
	if len(m.visible()) == 0 {
		m.scroll(-1)
		return
	}
	start, _ := m.itemRange(m.cursor)
	if start < m.offset {
		m.offset--
		return
	}
	if m.cursor > 0 {
		m.cursor--
		m.ensureVisible()
	}
}

// scroll moves the screen by n lines and keeps the cursor on an item that is
// on screen.
func (m *Model) scroll(n int) {
	m.offset += n
	m.clampOffset()
	items := len(m.visible())
	for i := range items {
		start, end := m.itemRange(i)
		if end > m.offset && start < m.offset+m.bodyHeight() {
			// The current item stays if it is still (partly) on screen.
			cs, ce := m.itemRange(m.cursor)
			if ce > m.offset && cs < m.offset+m.bodyHeight() {
				return
			}
			m.cursor = i
			if n < 0 {
				// Scrolling up: take the last item on screen instead.
				for j := items - 1; j >= i; j-- {
					s, _ := m.itemRange(j)
					if s < m.offset+m.bodyHeight() {
						m.cursor = j
						break
					}
				}
			}
			return
		}
	}
}

func (m *Model) click(y int) tea.Cmd {
	// An overlay covers the items, so a click goes to it, not to what is
	// underneath.
	if m.help {
		m.help = false
		return nil
	}
	if m.picking != nil {
		links := m.picking
		m.picking = nil
		// Matches body(): the chooser's heading and links take the last rows.
		shown := min(len(links)+1, m.bodyHeight())
		if n := y - (m.bodyHeight() - shown + 1); n >= 1 && n < shown {
			return m.openURL(links[n-1])
		}
		return nil
	}
	row := y - 1 + m.offset
	lines := m.lines()
	if y < 1 || y > m.bodyHeight() || row >= len(lines) || lines[row].item < 0 {
		return nil
	}
	if lines[row].item == m.cursor {
		m.setExpanded(func(open bool) bool { return !open })
		return nil
	}
	m.cursor = lines[row].item
	m.ensureVisible()
	return nil
}

// bodyHeight is the rows between the header and the footer.
func (m *Model) bodyHeight() int {
	return max(m.height-2, 1)
}

func (m *Model) clampOffset() {
	m.offset = min(m.offset, max(len(m.lines())-m.bodyHeight(), 0))
	m.offset = max(m.offset, 0)
}

// itemRange is the body lines [start, end) of the i-th visible item.
func (m *Model) itemRange(i int) (int, int) {
	start, end := -1, -1
	for n, l := range m.lines() {
		if l.item == i {
			if start < 0 {
				start = n
			}
			end = n + 1
		}
	}
	return start, end
}

// ensureVisible scrolls so the cursor's item is on screen: all of it if it
// fits, else its top. The group heading above it comes along when it fits.
func (m *Model) ensureVisible() {
	start, end := m.itemRange(m.cursor)
	if start < 0 {
		return
	}
	h := m.bodyHeight()
	lines := m.lines()
	top := start
	if top > 0 && lines[top-1].heading && end-(top-1) <= h {
		top--
	}
	switch {
	case top < m.offset:
		m.offset = top
	case end > m.offset+h:
		m.offset = min(top, end-h)
	}
	m.clampOffset()
}

// line is one rendered body line; item is the visible item it belongs to,
// -1 for headings and text.
type line struct {
	text string
	item int
	// key is the key of the item the line belongs to; for a group heading,
	// of the group's first item. "" for other text.
	key     string
	heading bool
}

var (
	faint       = lipgloss.NewStyle().Faint(true)
	headStyle   = lipgloss.NewStyle().Bold(true)
	idStyle     = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Yellow)
	selected    = lipgloss.NewStyle().Reverse(true)
	errStyle    = lipgloss.NewStyle().Foreground(lipgloss.Red)
	pointer     = lipgloss.NewStyle().Foreground(lipgloss.Magenta).Bold(true)
	titleStyle  = lipgloss.NewStyle().Bold(true)
	statusStyle = lipgloss.NewStyle().Foreground(lipgloss.Green)
)

func (m *Model) lines() []line {
	key := linesKey{gen: m.gen, width: m.width, cursor: m.cursor, showDone: m.showDone}
	if m.cache != nil && key == m.cacheKey {
		return m.cache
	}
	m.cache, m.cacheKey = m.renderLines(), key
	return m.cache
}

func (m *Model) renderLines() []line {
	w := max(m.width, 10)
	var out []line
	text := func(s string, st lipgloss.Style) {
		for _, l := range render.Wrap(render.Inline(s), w) {
			out = append(out, line{text: render.EncodeWith(l, st), item: -1})
		}
	}
	if !m.doc.Parsed {
		for _, l := range strings.Split(strings.TrimRight(m.doc.Raw, "\n"), "\n") {
			text(l, lipgloss.NewStyle())
		}
		return out
	}
	items := m.visible()
	counts := map[actions.Mark]int{}
	refs := 0
	for _, r := range items {
		if r.reference {
			refs++
		} else {
			counts[r.Mark]++
		}
	}
	heading := func(label, key string) {
		out = append(out, line{text: headStyle.Render(label + strings.Repeat("─", max(w-lipgloss.Width(label), 0))), item: -1, key: key, heading: true})
	}
	add := func(i int, r row) {
		ls := m.itemLines(i, r, w)
		for j := range ls {
			ls[j].key = r.position()
		}
		out = append(out, ls...)
	}
	if refs > 0 {
		heading(fmt.Sprintf("── 🚧 作業を止めている原因 %d ", refs), items[0].position())
		for i, r := range items[:refs] {
			add(i, r)
		}
	}
	for _, p := range m.doc.Preface {
		text(p, faint)
	}
	group := actions.Mark(-1)
	for i, r := range items[refs:] {
		if r.Mark != group {
			group = r.Mark
			heading(fmt.Sprintf("── %s %d ", group.Label(), counts[group]), r.position())
		}
		add(i+refs, r)
	}
	if len(items) == 0 {
		text("(nothing to do)", faint)
	}
	return out
}

func (m *Model) itemLines(i int, r row, w int) []line {
	it := r.Item
	open := m.expanded[it.Key()]
	isCur := i == m.cursor
	hasBody := len(it.Body) > 0
	marker := "  "
	switch {
	case isCur:
		marker = pointer.Render(markerRune(open, hasBody)) + " "
	case open || hasBody:
		marker = markerRune(open, hasBody) + " "
	}
	segs, _ := render.Highlight(titleSegments(it), m.search)
	base := lipgloss.NewStyle()
	if !it.Mark.Open() {
		base = faint
	}
	if isCur {
		base = base.Inherit(selected)
	}
	var title [][]render.Segment
	if isCur || open {
		title = render.Wrap(segs, w-2)
	} else {
		title = [][]render.Segment{render.Truncate(segs, w-2)}
	}
	var out []line
	for n, l := range title {
		prefix := "  "
		if n == 0 {
			prefix = marker
		}
		out = append(out, line{text: prefix + encodeTitle(l, it.ID, n == 0, base), item: i})
	}
	if st, ok := m.replies[it.Key()]; ok {
		previous := st.previousQuestion(it)
		if !previous || !r.reference {
			if previous {
				out = append(out, line{text: faint.Render(fit("  Reply to previous question", w)), item: i})
			}
			out = append(out, line{text: "  " + replyLine(st, m.events[st.receipt], w-2, previous), item: i})
		}
	}
	if !open {
		return out
	}
	for _, b := range it.Body {
		out = append(out, bodyLines(b, w, i, m.search)...)
	}
	return out
}

// titleSegments is the item's first line: its ID and title.
func titleSegments(it actions.Item) []render.Segment {
	var segs []render.Segment
	if it.ID != "" {
		segs = append(segs, render.Segment{Text: it.ID, Bold: true}, render.Segment{Text: " "})
	}
	return append(segs, render.Inline(it.Title)...)
}

var (
	sentStyle    = lipgloss.NewStyle().Foreground(lipgloss.Green)
	pendingStyle = lipgloss.NewStyle().Foreground(lipgloss.Yellow)
)

func replyLine(st replyState, events map[string]time.Time, w int, previous bool) string {
	var s string
	style := faint
	switch st.state {
	case statePending:
		s, style = fmt.Sprintf("↳ sending %q soon: u to undo", st.text), pendingStyle
	case stateSending:
		s, style = fmt.Sprintf("↳ sending %q…", st.text), pendingStyle
	case stateSent:
		s, style = fmt.Sprintf("↳ sent %q %s", st.text, st.at.Format("15:04")), sentStyle
		for _, state := range []string{statusRelayed, statusAcked} {
			if at, ok := events[state]; ok {
				s += fmt.Sprintf(" · %s %s", state, at.In(st.at.Location()).Format("15:04"))
			}
		}
	case stateFailed:
		s, style = fmt.Sprintf("↳ failed %q: %s", st.text, st.err), errStyle
		if !previous {
			s += " (R to retry)"
		}
	}
	return style.Render(fit(s, w))
}

func markerRune(open, hasBody bool) string {
	switch {
	case open:
		return "▾"
	case hasBody:
		return "▸"
	default:
		return "›"
	}
}

// encodeTitle renders a title line, coloring the leading ID on its first line.
func encodeTitle(l []render.Segment, id string, first bool, base lipgloss.Style) string {
	if !first || id == "" {
		return render.EncodeWith(l, base)
	}
	// A search match splits the ID into several segments.
	n, rest := 0, id
	for n < len(l) && rest != "" && l[n].Bold {
		r, ok := strings.CutPrefix(rest, l[n].Text)
		if !ok {
			break
		}
		n, rest = n+1, r
	}
	if rest != "" {
		return render.EncodeWith(l, base)
	}
	return render.EncodeWith(l[:n], idStyle.Inherit(base)) + render.EncodeWith(l[n:], base)
}

// bodyLines renders one body line: list markers become bullets and wrapped
// lines hang under the text, keeping the source's nesting.
func bodyLines(src string, w, item int, query string) []line {
	if strings.TrimSpace(src) == "" {
		return []line{{item: item}}
	}
	indent, bullet, trimmed := splitBody(src)
	hang := indent + lipgloss.Width(bullet)
	segs, _ := render.Highlight(render.Inline(trimmed), query)
	var out []line
	for n, l := range render.Wrap(segs, max(w-hang, 4)) {
		lead := strings.Repeat(" ", hang)
		if n == 0 {
			lead = strings.Repeat(" ", indent) + faint.Render(bullet)
		}
		out = append(out, line{text: lead + render.Encode(l), item: item})
	}
	return out
}

// splitBody splits a body line into its indent on screen, its bullet ("" when
// it is not a list item) and its text.
func splitBody(src string) (indent int, bullet, text string) {
	text = strings.TrimLeft(src, " \t")
	indent = 4 + (len(src) - len(text))
	for _, mk := range []string{"- ", "* ", "+ "} {
		if rest, ok := strings.CutPrefix(text, mk); ok {
			return indent, "• ", rest
		}
	}
	return indent, "", text
}

func (m *Model) View() tea.View {
	var v tea.View
	v.AltScreen = true
	if m.mouse {
		v.MouseMode = tea.MouseModeCellMotion
	}
	if m.width == 0 || m.height == 0 {
		return v
	}
	rows := make([]string, 0, m.height)
	rows = append(rows, m.header())
	body := m.body()
	rows = append(rows, body...)
	for len(rows) < m.height-1 {
		rows = append(rows, "")
	}
	if m.height > 1 {
		rows = append(rows, m.footer())
	}
	v.SetContent(strings.Join(rows, "\n"))
	return v
}

func (m *Model) body() []string {
	h := m.bodyHeight()
	if m.help {
		return helpLines(h)
	}
	if m.missing {
		return []string{faint.Render(fit("waiting for "+m.path, m.width))}
	}
	lines := m.lines()
	var out []string
	for i := m.offset; i < len(lines) && len(out) < h; i++ {
		out = append(out, lines[i].text)
	}
	if m.picking != nil {
		// The chooser takes the bottom rows of the body.
		var pick []string
		pick = append(pick, headStyle.Render("open which link? (1-"+strconv.Itoa(len(m.picking))+", esc to cancel)"))
		for n, u := range m.picking {
			pick = append(pick, fit(strconv.Itoa(n+1)+" "+u, m.width))
		}
		pick = pick[:min(len(pick), h)]
		for len(out) < h {
			out = append(out, "")
		}
		out = append(out[:h-len(pick)], pick...)
	}
	return out
}

func (m *Model) header() string {
	title := m.doc.Title
	if title == "" {
		title = filepath.Base(m.path)
	}
	right := fmt.Sprintf("open %d", m.openCount())
	if !m.modTime.IsZero() {
		right += " · " + m.modTime.Format("15:04")
	}
	room := m.width - lipgloss.Width(right) - 1
	if room < 4 {
		return fit(right, m.width)
	}
	left := fit(title, room)
	return titleStyle.Render(left) + strings.Repeat(" ", max(m.width-lipgloss.Width(left)-lipgloss.Width(right), 1)) + faint.Render(right)
}

func (m *Model) footer() string {
	if m.inputting {
		return m.input.View()
	}
	switch {
	case m.loadErr != nil:
		return errStyle.Render(fit("error: "+m.loadErr.Error(), m.width))
	case m.status != "":
		return statusStyle.Render(fit(m.status, m.width))
	}
	mouse := "m mouse off"
	if m.mouse {
		mouse = "m mouse on"
	}
	// The mouse state comes first: a narrow pane cuts the end of the line.
	hint := mouse + " · j/k move · enter open · o link · y copy id · ? help"
	if m.replyFn != nil {
		hint = mouse + " · j/k move · enter open · R reply · u undo · ? help"
	}
	return faint.Render(fit(hint, m.width))
}

func helpLines(h int) []string {
	lines := []string{
		"j/k ↓/↑     move (scrolls through a long open item first)",
		"ctrl-d/u    half page down / up",
		"pgdn/pgup   page down / up",
		"g/G         first / last",
		"enter space open / close",
		"l/h         open / close",
		"E/C         open all / close all",
		"a           show / hide done (✅) items",
		"/           search the items (ignores case; esc cancels)",
		"n/N         next / previous match",
		"esc         clear the search highlight",
		"o           open the item's link",
		"y           copy the item's number to reply with",
		"R           reply to the item (with --reply-cmd)",
		"u           undo the reply being sent",
		"r           reload",
		"m           capture the mouse / give it back to the terminal",
		"mouse       (captured) wheel scrolls, click selects, click again opens",
		"            (released) select and copy text, click links",
		"q           quit",
		"",
		"press any key to go back",
	}
	return lines[:min(len(lines), h)]
}

// fit cuts s to width columns.
func fit(s string, width int) string {
	return render.Encode(render.Truncate(render.Inline(s), width))
}
