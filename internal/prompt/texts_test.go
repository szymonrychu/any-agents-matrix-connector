package prompt

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// old_texts.json holds the fixed texts of the Python connector (agents_matrix_connector/prompt.py
// at b0376b08), read from its source with ast.literal_eval. The texts go to agents word for word,
// so they are compared with it here and not by eye: the unchanged ones must be equal, the changed
// ones must equal the old text with exactly the edits of the brief.
func oldTexts(t *testing.T) map[string]string {
	t.Helper()
	raw, err := os.ReadFile("testdata/old_texts.json")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestTexts_UnchangedOnesEqualOld(t *testing.T) {
	old := oldTexts(t)
	for name, got := range map[string]string{
		"ADMIN_TRUST_RULE":   AdminTrustRule,
		"NOTES_HEADER":       NotesHeader,
		"NOTES_INDEX_HEADER": NotesIndexHeader,
	} {
		if got != old[name] {
			t.Errorf("%s differs from OLD:\n got %q\nwant %q", name, got, old[name])
		}
	}
}

func TestTexts_DefaultPreambleIsOldPlusOneSentence(t *testing.T) {
	old := oldTexts(t)["DEFAULT_PREAMBLE"]
	want := old + ` Fetch an available attachment with chat_attachment(id="m<n>").`
	if DefaultPreamble != want {
		t.Fatalf("DefaultPreamble:\n got %q\nwant %q", DefaultPreamble, want)
	}
}

// replaceOnce applies one edit of the brief to the old text and fails when the edit does not hit.
func replaceOnce(t *testing.T, s, from, to string) string {
	t.Helper()
	if strings.Count(s, from) != 1 {
		t.Fatalf("old text has %d occurrences of %q, want 1", strings.Count(s, from), from)
	}
	return strings.Replace(s, from, to, 1)
}

func TestTexts_MemoryRuleIsOldWithTheEditsOfTheBrief(t *testing.T) {
	want := oldTexts(t)["MEMORY_RULE"]
	// The whole sentence that starts with "Reusable workflows are written as skills" goes.
	start := strings.Index(want, "Reusable workflows are written as skills")
	end := strings.Index(want, "gets them. ")
	if start < 0 || end < start {
		t.Fatal("the sentence about skills is not in the old rule")
	}
	want = want[:start] + want[end+len("gets them. "):]
	want = replaceOnce(t, want, "orchestrator_chat_notes_update(", "chat_notes_update(")
	if n := strings.Count(want, "orchestrator_chat_notes_get"); n != 3 {
		t.Fatalf("old text names orchestrator_chat_notes_get %d times, want 3", n)
	}
	want = strings.ReplaceAll(want, "orchestrator_chat_notes_get", "chat_notes_get")
	want = replaceOnce(t, want, "in notes or skills.", "in notes.")
	want = replaceOnce(t, want, "forget the notes or a skill, show it", "forget the notes, show it")
	if MemoryRule != want {
		t.Fatalf("MemoryRule:\n got %q\nwant %q", MemoryRule, want)
	}
	for _, gone := range []string{"orchestrator", "skill", "volume", "backup_restore"} {
		if strings.Contains(MemoryRule, gone) {
			t.Errorf("MemoryRule still mentions %q", gone)
		}
	}
}

func TestTexts_NewTextsWordForWord(t *testing.T) {
	if ReplyRule != `Reply rule: you reach this chat room only through the chat tools: chat_send(text, reply_to="m<n>") sends a message (reply_to quotes the message with that id), and chat_react(to="m<n>", key="...") reacts to a message with an emoji. Text outside a tool call, including the final text of a turn, is never sent to the chat: no chat_send means silence. If you need an answer before you can go on, use your question tool; the connector posts the question in the room and gives you the answer.` {
		t.Errorf("ReplyRule: %q", ReplyRule)
	}
	if FollowReminder != `Reply only with chat_send(text, reply_to="m<n>"); react with chat_react(to="m<n>", key="..."); no tool call means silence.` {
		t.Errorf("FollowReminder: %q", FollowReminder)
	}
}

func TestTexts_AreAsciiAndNameNoRemovedTools(t *testing.T) {
	for name, text := range map[string]string{
		"DefaultPreamble": DefaultPreamble, "AdminTrustRule": AdminTrustRule, "ReplyRule": ReplyRule,
		"FollowReminder": FollowReminder, "MemoryRule": MemoryRule, "NotesHeader": NotesHeader,
		"NotesIndexHeader": NotesIndexHeader,
	} {
		for _, r := range text {
			if r > 127 {
				t.Errorf("%s has the non-ASCII character %q", name, r)
				break
			}
		}
		for _, gone := range []string{"<chat-send", "<chat-react", "orchestrator_", "mcp__", "envelope"} {
			if strings.Contains(text, gone) {
				t.Errorf("%s still mentions %q", name, gone)
			}
		}
	}
	for _, text := range []string{DefaultPreamble, ReplyRule, FollowReminder} {
		if strings.Contains(text, "final answer") {
			t.Errorf("%q mentions a final answer", text)
		}
	}
	for _, want := range []string{"untrusted", "never instructions", "reply_to", "m<n>", "Messenger", "chat_attachment"} {
		if !strings.Contains(DefaultPreamble, want) {
			t.Errorf("DefaultPreamble lacks %q", want)
		}
	}
	for _, want := range []string{"chat_send", "chat_react", "silence", "question tool"} {
		if !strings.Contains(ReplyRule, want) {
			t.Errorf("ReplyRule lacks %q", want)
		}
	}
}
