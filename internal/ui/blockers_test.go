package ui

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kitagry/yourturn/internal/actions"
)

const blockerDoc = `
- **🔴 1 ordinary**
- **🟠 demo#3 🚧 Choose [plan](https://example.org/plan)?**
- **🟢 4 later 🚧**
- **⏳ 5 🚧 waiting**
- **✅ 6 🚧 done**
`

func TestBlockerReply(t *testing.T) {
	file := filepath.Join(t.TempDir(), "sent.json")
	rh := newReplyTest(t, file)
	load := func(doc string) {
		send(rh.harness, loadedMsg{doc: actions.Parse(doc)})
		send(rh.harness, key("g"))
	}
	check := func(want bool) {
		t.Helper()
		s := strings.Join(screen(rh.harness), "\n")
		if strings.Contains(s, "🚧 作業を止めている原因") != want || rh.m.openCount() != 4 || !strings.Contains(s, "this week 1") {
			t.Fatalf("want blocker %v:\n%s", want, s)
		}
	}
	load(blockerDoc)
	check(true)
	it, _ := rh.m.current()
	if it.ID != "demo#3" || strings.Join(itemLinks(it), "") != "https://example.org/plan" {
		t.Fatal(it)
	}
	send(rh.harness, key("R"))
	typeText(rh.harness, "yes")
	send(rh.harness, key("enter"))
	check(true)
	rh.fail = errors.New("offline")
	fire(t, rh, it.ID)
	check(true)
	rh.fail = nil
	rh.receipt = "receipt1"
	send(rh.harness, key("R"))
	send(rh.harness, key("enter"))
	fire(t, rh, it.ID)
	check(false)
	if cursorID(rh.harness) != it.ID || rh.sent[1].Text != "yes" || rh.sent[1].ID != it.ID {
		t.Fatal(rh.sent)
	}
	rh = newReplyTest(t, file)
	load(blockerDoc)
	check(false)
	if rh.m.replies[it.ID].receipt != "receipt1" {
		t.Fatal("lost receipt")
	}
	load(strings.Replace(blockerDoc, "plan", "option", 1))
	check(true)
	load(strings.ReplaceAll(blockerDoc, "🚧 ", ""))
	check(false)
}

func TestBlockerOldReply(t *testing.T) {
	for _, old := range []string{"ordinary", "🚧 previous"} {
		rh := newReplyTest(t, "")
		send(rh.harness, loadedMsg{doc: actions.Parse("- **🔴 1 " + old + "**")})
		send(rh.harness, key("R"))
		typeText(rh.harness, "yes")
		send(rh.harness, key("enter"))
		send(rh.harness, loadedMsg{doc: actions.Parse("- **🔴 1 🚧 new**")})
		fire(t, rh, "1")
		if !strings.Contains(strings.Join(screen(rh.harness), "\n"), "作業を止めている原因") {
			t.Fatal(old)
		}
	}
}

func TestBlockerPreviousQuestion(t *testing.T) {
	for _, fail := range []error{nil, errors.New("offline")} {
		dir := t.TempDir()
		file, status := filepath.Join(dir, "sent"), filepath.Join(dir, "status")
		rh := newStatusTest(t, file, status)
		rh.fail = fail
		send(rh.harness, loadedMsg{doc: actions.Parse("- **🔴 1 🚧 old version?**")})
		replyTo(t, rh, "1", "OK")
		if fail == nil {
			writeStatus(t, status, statusLine(receipt, "relayed", 15, 32), statusLine(receipt, "acked", 15, 40))
			rh = newStatusTest(t, file, status)
			send(rh.harness, loadedMsg{doc: actions.Parse("- **🔴 1 🚧 old version?**")})
			if strings.Contains(shown(rh.harness), "作業を止めている原因") {
				t.Fatal(shown(rh.harness))
			}
		}
		send(rh.harness, loadedMsg{doc: actions.Parse("- **🔴 1 🚧 another approach?**")})
		send(rh.harness, key("g"))
		top, list, ok := strings.Cut(shown(rh.harness), "🔴 urgent")
		if !ok || strings.Contains(top, "OK") || !strings.Contains(top, "another approach") || !strings.Contains(list, "previous question") || !strings.Contains(list, "OK") || strings.Contains(list, "R to retry") {
			t.Error(shown(rh.harness))
		}
		if fail == nil && !strings.Contains(list, "relayed 15:32 · acked 15:40") {
			t.Error(list)
		}
		send(rh.harness, key("R"))
		if rh.m.input.Value() != "" {
			t.Error("prefilled an old answer")
		}
		send(rh.harness, key("enter"))
		if rh.m.replies["1"].state == statePending {
			t.Error("queued an old answer")
		}
	}
}

func TestBlockerSearch(t *testing.T) {
	h := newTest(t, "- **🔴 1 plan A**\n- **🟢 2 🚧 plan B**", 60, 20)
	send(h, key("/"))
	typeText(h, "plan")
	for _, step := range []struct{ key, id, count string }{{"enter", "2", "1 of 2"}, {"n", "1", "2 of 2"}, {"n", "2", "1 of 2"}, {"N", "1", "2 of 2"}} {
		send(h, key(step.key))
		if cursorID(h) != step.id || !strings.Contains(h.m.status, step.count) || step.id == "2" && h.m.cursor != 0 {
			t.Fatalf("%s: %s at %d", step.key, h.m.status, h.m.cursor)
		}
	}
}
