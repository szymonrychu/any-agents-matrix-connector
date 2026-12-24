package v1alpha1_test

import (
	"fmt"
	"os"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/crdtest"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
)

type object = map[string]any

const (
	connectorKind = "MatrixConnector"
	roomKind      = "MatrixRoom"
	ruleKind      = "MatrixAccessRule"
)

func newObject(kind, namespace, name string, spec object) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: object{
		"apiVersion": v1alpha1.GroupVersion.String(),
		"kind":       kind,
		"metadata":   object{"name": name, "namespace": namespace},
		"spec":       spec,
	}}
}

// merge returns base with the keys of over; a key whose value is nil is removed.
func merge(base, over object) object {
	out := object{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		if v == nil {
			delete(out, k)
			continue
		}
		out[k] = v
	}
	return out
}

func room(over object) object {
	return merge(object{"roomID": "!abcdefg:example.com"}, over)
}

func rule(over object) object {
	return merge(object{"list": "Allow", "kind": "Room", "value": "!abcdefg:example.com"}, over)
}

func agent(name string) object { return object{"namespace": "kagent", "name": name} }

func chars(n int) string { return strings.Repeat("a", n) }

// check says whether err is the refusal wanted: no error when want is empty, else an Invalid error
// that names the field path want.
func check(t *testing.T, err error, want string) {
	t.Helper()
	switch {
	case want == "" && err != nil:
		t.Errorf("refused, want accepted: %v", err)
	case want != "" && err == nil:
		t.Errorf("accepted, want a refusal at %s", want)
	case want != "" && !apierrors.IsInvalid(err):
		t.Errorf("want an Invalid error at %s, got %v", want, err)
	case want != "" && !strings.Contains(err.Error(), want):
		t.Errorf("want the refusal at %s, got %v", want, err)
	}
}

type createCase struct {
	name string
	kind string
	spec object
	want string // empty: accepted; else the field path of the refusal
}

func runCreates(t *testing.T, cases []createCase) {
	t.Helper()
	c := crdtest.New(t)
	for i, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			obj := newObject(tt.kind, c.Namespace, fmt.Sprintf("case-%d", i), tt.spec)
			check(t, c.Client.Create(t.Context(), obj), tt.want)
		})
	}
}

type updateCase struct {
	name   string
	kind   string
	before object
	after  object
	want   string
}

func runUpdates(t *testing.T, cases []updateCase) {
	t.Helper()
	c := crdtest.New(t)
	for i, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			obj := newObject(tt.kind, c.Namespace, fmt.Sprintf("case-%d", i), tt.before)
			if err := c.Client.Create(t.Context(), obj); err != nil {
				t.Fatalf("the object before the update is refused: %v", err)
			}
			obj.Object["spec"] = tt.after
			check(t, c.Client.Update(t.Context(), obj), tt.want)
		})
	}
}

// Every example of the contract decodes strictly into the Go types, is accepted, and its status is
// accepted through the status subresource.
func TestContractExamples(t *testing.T) {
	examples := []struct {
		file string
		obj  client.Object
		kind string
	}{
		{"connector.yaml", &v1alpha1.MatrixConnector{}, connectorKind},
		{"room.yaml", &v1alpha1.MatrixRoom{}, roomKind},
		{"rule.yaml", &v1alpha1.MatrixAccessRule{}, ruleKind},
	}
	c := crdtest.New(t)
	for _, ex := range examples {
		t.Run(ex.kind, func(t *testing.T) {
			raw, err := os.ReadFile("testdata/" + ex.file)
			if err != nil {
				t.Fatal(err)
			}
			if err := yaml.UnmarshalStrict(raw, ex.obj); err != nil {
				t.Fatalf("the Go types do not read the example: %v", err)
			}
			ex.obj.SetNamespace(c.Namespace)
			if err := c.Client.Create(t.Context(), ex.obj); err != nil {
				t.Fatal(err)
			}
			// Create drops the status; the connector writes it through the subresource.
			if err := yaml.UnmarshalStrict(raw, ex.obj); err != nil {
				t.Fatal(err)
			}
			ex.obj.SetNamespace(c.Namespace)
			var live client.Object
			switch ex.obj.(type) {
			case *v1alpha1.MatrixConnector:
				live = &v1alpha1.MatrixConnector{}
			case *v1alpha1.MatrixRoom:
				live = &v1alpha1.MatrixRoom{}
			default:
				live = &v1alpha1.MatrixAccessRule{}
			}
			if err := c.Client.Get(t.Context(), client.ObjectKeyFromObject(ex.obj), live); err != nil {
				t.Fatal(err)
			}
			ex.obj.SetResourceVersion(live.GetResourceVersion())
			if err := c.Client.Status().Update(t.Context(), ex.obj); err != nil {
				t.Fatalf("the status of the example is refused: %v", err)
			}
		})
	}
}

func TestConnectorSpec(t *testing.T) {
	runCreates(t, []createCase{
		{"empty spec", connectorKind, object{}, ""},
		{"default policy Allow", connectorKind, object{"defaultPolicy": "Allow"}, ""},
		{"default policy unknown", connectorKind, object{"defaultPolicy": "allow"}, "spec.defaultPolicy"},
		{"group trigger All", connectorKind, object{"groupTrigger": "All"}, ""},
		{"group trigger unknown", connectorKind, object{"groupTrigger": "Always"}, "spec.groupTrigger"},
		{"default agent", connectorKind, object{"defaultAgent": agent("owner-chat")}, ""},
		{"default agent without name", connectorKind, object{"defaultAgent": object{"namespace": "kagent"}}, "spec.defaultAgent.name"},
		{"default agent without namespace", connectorKind, object{"defaultAgent": object{"name": "a"}}, "spec.defaultAgent.namespace"},
		{"default agent name upper case", connectorKind, object{"defaultAgent": agent("Owner")}, "spec.defaultAgent.name"},
		{"default agent name with underscore", connectorKind, object{"defaultAgent": agent("owner_chat")}, "spec.defaultAgent.name"},
		{"default agent name starts with a dash", connectorKind, object{"defaultAgent": agent("-owner")}, "spec.defaultAgent.name"},
		{"default agent name ends with a dash", connectorKind, object{"defaultAgent": agent("owner-")}, "spec.defaultAgent.name"},
		{"default agent name 63 chars", connectorKind, object{"defaultAgent": agent(chars(63))}, ""},
		{"default agent name 64 chars", connectorKind, object{"defaultAgent": agent(chars(64))}, "spec.defaultAgent.name"},
		{"default agent namespace with a dot", connectorKind, object{"defaultAgent": object{"namespace": "a.b", "name": "x"}}, "spec.defaultAgent.namespace"},
		{"preamble 16384 chars", connectorKind, object{"preamble": chars(16384)}, ""},
		{"preamble 16385 chars", connectorKind, object{"preamble": chars(16385)}, "spec.preamble"},
		{"memory rule 16384 chars", connectorKind, object{"turns": object{"memoryRule": chars(16384)}}, ""},
		{"memory rule 16385 chars", connectorKind, object{"turns": object{"memoryRule": chars(16385)}}, "spec.turns.memoryRule"},
		{"owner room id", connectorKind, object{"ownerRoomID": "!owner:example.com"}, ""},

		{"run timeout 1m", connectorKind, object{"turns": object{"runTimeout": "1m"}}, ""},
		{"run timeout 24h", connectorKind, object{"turns": object{"runTimeout": "24h"}}, ""},
		{"run timeout 4h30m", connectorKind, object{"turns": object{"runTimeout": "4h30m"}}, ""},
		{"run timeout 4h0m0s", connectorKind, object{"turns": object{"runTimeout": "4h0m0s"}}, ""},
		{"run timeout 59s", connectorKind, object{"turns": object{"runTimeout": "59s"}}, "spec.turns.runTimeout"},
		{"run timeout 24h1m", connectorKind, object{"turns": object{"runTimeout": "24h1m"}}, "spec.turns.runTimeout"},
		{"run timeout 25h", connectorKind, object{"turns": object{"runTimeout": "25h"}}, "spec.turns.runTimeout"},
		{"run timeout not a duration", connectorKind, object{"turns": object{"runTimeout": "soon"}}, "spec.turns.runTimeout"},
		{"run timeout negative", connectorKind, object{"turns": object{"runTimeout": "-30m"}}, "spec.turns.runTimeout"},
		{"run timeout without unit", connectorKind, object{"turns": object{"runTimeout": "30"}}, "spec.turns.runTimeout"},
		{"run timeout empty", connectorKind, object{"turns": object{"runTimeout": ""}}, "spec.turns.runTimeout"},
		{"media mention window 1s", connectorKind, object{"turns": object{"mediaMentionWindow": "1s"}}, ""},
		{"media mention window 999ms", connectorKind, object{"turns": object{"mediaMentionWindow": "999ms"}}, "spec.turns.mediaMentionWindow"},
		{"media mention window 100h", connectorKind, object{"turns": object{"mediaMentionWindow": "100h"}}, ""},
		{"max new sessions 1", connectorKind, object{"turns": object{"maxNewSessions": 1}}, ""},
		{"max new sessions 0", connectorKind, object{"turns": object{"maxNewSessions": 0}}, "spec.turns.maxNewSessions"},
		{"max queued per room 0", connectorKind, object{"turns": object{"maxQueuedPerRoom": 0}}, "spec.turns.maxQueuedPerRoom"},
		{"max inbound chars 100", connectorKind, object{"turns": object{"maxInboundChars": 100}}, ""},
		{"max inbound chars 99", connectorKind, object{"turns": object{"maxInboundChars": 99}}, "spec.turns.maxInboundChars"},
		{"reply chunk chars 100", connectorKind, object{"turns": object{"replyChunkChars": 100}}, ""},
		{"reply chunk chars 20000", connectorKind, object{"turns": object{"replyChunkChars": 20000}}, ""},
		{"reply chunk chars 99", connectorKind, object{"turns": object{"replyChunkChars": 99}}, "spec.turns.replyChunkChars"},
		{"reply chunk chars 20001", connectorKind, object{"turns": object{"replyChunkChars": 20001}}, "spec.turns.replyChunkChars"},

		{"sends per minute 0", connectorKind, object{"agentLimits": object{"sendsPerMinute": 0}}, "spec.agentLimits.sendsPerMinute"},
		{"room chunks per hour 0", connectorKind, object{"agentLimits": object{"roomChunksPerHour": 0}}, "spec.agentLimits.roomChunksPerHour"},
		{"room requests per hour 0", connectorKind, object{"agentLimits": object{"roomRequestsPerHour": 0}}, "spec.agentLimits.roomRequestsPerHour"},
		{"attachment requests 0", connectorKind, object{"agentLimits": object{"attachmentRequestsPer10Minutes": 0}}, "spec.agentLimits.attachmentRequestsPer10Minutes"},
		{"files per send 0", connectorKind, object{"agentLimits": object{"filesPerSend": 0}}, "spec.agentLimits.filesPerSend"},
		{"image max bytes 0", connectorKind, object{"agentLimits": object{"imageMaxBytes": 0}}, "spec.agentLimits.imageMaxBytes"},
		{"file max bytes 0", connectorKind, object{"agentLimits": object{"fileMaxBytes": 0}}, "spec.agentLimits.fileMaxBytes"},
		{"room file bytes per hour 0", connectorKind, object{"agentLimits": object{"roomFileBytesPerHour": 0}}, "spec.agentLimits.roomFileBytesPerHour"},
		{"all agent limits at their defaults", connectorKind, object{"agentLimits": object{
			"sendsPerMinute": 20, "roomChunksPerHour": 60, "roomRequestsPerHour": 10, "attachmentRequestsPer10Minutes": 10,
			"filesPerSend": 4, "imageMaxBytes": 8000000, "fileMaxBytes": 25000000, "roomFileBytesPerHour": 209715200,
		}}, ""},
		{"int64 above 32 bits", connectorKind, object{"agentLimits": object{"fileMaxBytes": 5000000000}}, ""},
		{"inbound max bytes 0", connectorKind, object{"inboundMedia": object{"maxBytes": 0}}, "spec.inboundMedia.maxBytes"},
		{"inbound attach max bytes 0", connectorKind, object{"inboundMedia": object{"attachMaxBytes": 0}}, "spec.inboundMedia.attachMaxBytes"},
		{"image max edge 0", connectorKind, object{"inboundMedia": object{"imageMaxEdge": 0}}, "spec.inboundMedia.imageMaxEdge"},
		{"image max pixels 0", connectorKind, object{"inboundMedia": object{"imageMaxPixels": 0}}, "spec.inboundMedia.imageMaxPixels"},
		{"inbound media at its defaults", connectorKind, object{"inboundMedia": object{
			"maxBytes": 26214400, "attachMaxBytes": 6291456, "imageMaxEdge": 2576, "imageMaxPixels": 16000000,
		}}, ""},

		{"notes max chars 100", connectorKind, object{"notes": object{"maxChars": 100, "sectionMaxChars": 100}}, ""},
		{"notes max chars 99", connectorKind, object{"notes": object{"maxChars": 99}}, "spec.notes.maxChars"},
		{"notes max chars 32000", connectorKind, object{"notes": object{"maxChars": 32000}}, ""},
		{"notes max chars 32001", connectorKind, object{"notes": object{"maxChars": 32001}}, "spec.notes.maxChars"},
		{"notes section 99", connectorKind, object{"notes": object{"sectionMaxChars": 99}}, "spec.notes.sectionMaxChars"},
		{"notes section 32001", connectorKind, object{"notes": object{"sectionMaxChars": 32001, "maxChars": 32000}}, "spec.notes.sectionMaxChars"},
		{"notes section equals max", connectorKind, object{"notes": object{"maxChars": 5000, "sectionMaxChars": 5000}}, ""},
		{"notes section above max", connectorKind, object{"notes": object{"maxChars": 5000, "sectionMaxChars": 5001}}, "spec.notes"},
		{"notes max below the default section", connectorKind, object{"notes": object{"maxChars": 3999}}, "spec.notes"},
		{"notes max equals the default section", connectorKind, object{"notes": object{"maxChars": 4000}}, ""},
		{"notes section above the default max", connectorKind, object{"notes": object{"sectionMaxChars": 20001}}, "spec.notes"},
		{"notes section equals the default max", connectorKind, object{"notes": object{"sectionMaxChars": 20000}}, ""},
		{"notes section alone below the default max", connectorKind, object{"notes": object{"sectionMaxChars": 5000}}, ""},
		{"notes empty", connectorKind, object{"notes": object{}}, ""},

		{"history retention 1 day", connectorKind, object{"history": object{"retentionDays": 1}}, ""},
		{"history retention 0 days", connectorKind, object{"history": object{"retentionDays": 0}}, "spec.history.retentionDays"},
		{"history crawl off", connectorKind, object{"history": object{"crawlMaxEvents": 0}}, ""},
		{"history crawl negative", connectorKind, object{"history": object{"crawlMaxEvents": -1}}, "spec.history.crawlMaxEvents"},

		{"agent entry", connectorKind, object{"agents": []any{merge(agent("owner-chat"), object{"runTimeout": "4h", "mayRequestRooms": true})}}, ""},
		{"agent entry without name", connectorKind, object{"agents": []any{object{"namespace": "kagent"}}}, "spec.agents[0].name"},
		{"agent entry with a bad name", connectorKind, object{"agents": []any{agent("Bad_Name")}}, "spec.agents[0].name"},
		{"agent entry run timeout 30s", connectorKind, object{"agents": []any{merge(agent("a"), object{"runTimeout": "30s"})}}, "spec.agents[0].runTimeout"},
		{"agent entry run timeout 25h", connectorKind, object{"agents": []any{merge(agent("a"), object{"runTimeout": "25h"})}}, "spec.agents[0].runTimeout"},
		{"same agent twice", connectorKind, object{"agents": []any{agent("a"), agent("a")}}, "spec.agents[1]"},
		{"same name in two namespaces", connectorKind, object{"agents": []any{agent("a"), object{"namespace": "other", "name": "a"}}}, ""},
		{"64 agents", connectorKind, object{"agents": agentList(64)}, ""},
		{"65 agents", connectorKind, object{"agents": agentList(65)}, "spec.agents"},
	})
}

func agentList(n int) []any {
	out := make([]any, n)
	for i := range out {
		out[i] = agent(fmt.Sprintf("agent-%d", i))
	}
	return out
}

func TestRoomSpec(t *testing.T) {
	aliases := func(n, size int) []any {
		out := make([]any, n)
		for i := range out {
			out[i] = fmt.Sprintf("%0*d", size, i)
		}
		return out
	}
	runCreates(t, []createCase{
		{"minimal", roomKind, room(nil), ""},
		{"room id of room version 12", roomKind, room(object{"roomID": "!abcdefg"}), ""},
		{"room id with a second colon", roomKind, room(object{"roomID": "!a:example.com:8448"}), ""},
		{"all fields", roomKind, room(object{
			"description": "My own chat", "agentRef": agent("owner-chat"), "trigger": "All", "runTimeout": "4h", "paused": true,
			"agentsMayInitiate": true, "agentsMaySendFiles": true, "anonymizeNames": true, "agentAliases": []any{"Bot", "Assistant"},
		}), ""},
		{"no room id", roomKind, room(object{"roomID": nil}), "spec.roomID"},
		{"empty room id", roomKind, room(object{"roomID": ""}), "spec.roomID"},
		{"room id of a user", roomKind, room(object{"roomID": "@a:example.com"}), "spec.roomID"},
		{"room id of an alias", roomKind, room(object{"roomID": "#a:example.com"}), "spec.roomID"},
		{"room id without a sigil", roomKind, room(object{"roomID": "abc:example.com"}), "spec.roomID"},
		{"room id only a sigil", roomKind, room(object{"roomID": "!"}), "spec.roomID"},
		{"room id without a local part", roomKind, room(object{"roomID": "!:example.com"}), "spec.roomID"},
		{"room id without a server", roomKind, room(object{"roomID": "!a:"}), "spec.roomID"},
		{"room id with a space", roomKind, room(object{"roomID": "!a b:example.com"}), "spec.roomID"},
		{"room id with a newline", roomKind, room(object{"roomID": "!a:example.com\n"}), "spec.roomID"},
		{"room id of 255 chars", roomKind, room(object{"roomID": "!" + chars(254)}), ""},
		{"room id of 256 chars", roomKind, room(object{"roomID": "!" + chars(255)}), "spec.roomID"},
		{"description 200 chars", roomKind, room(object{"description": chars(200)}), ""},
		{"description 201 chars", roomKind, room(object{"description": chars(201)}), "spec.description"},
		{"agent without namespace", roomKind, room(object{"agentRef": object{"name": "a"}}), "spec.agentRef.namespace"},
		{"agent with a bad name", roomKind, room(object{"agentRef": agent("A")}), "spec.agentRef.name"},
		{"trigger Mention", roomKind, room(object{"trigger": "Mention"}), ""},
		{"trigger unknown", roomKind, room(object{"trigger": "mention"}), "spec.trigger"},
		{"run timeout 1m", roomKind, room(object{"runTimeout": "1m"}), ""},
		{"run timeout 24h", roomKind, room(object{"runTimeout": "24h"}), ""},
		{"run timeout 59s", roomKind, room(object{"runTimeout": "59s"}), "spec.runTimeout"},
		{"run timeout 24h1s", roomKind, room(object{"runTimeout": "24h1s"}), "spec.runTimeout"},
		{"run timeout not a duration", roomKind, room(object{"runTimeout": "long"}), "spec.runTimeout"},
		{"paused is a bool", roomKind, room(object{"paused": "yes"}), "spec.paused"},
		{"10 aliases", roomKind, room(object{"agentAliases": aliases(10, 5)}), ""},
		{"11 aliases", roomKind, room(object{"agentAliases": aliases(11, 5)}), "spec.agentAliases"},
		{"alias of 64 chars", roomKind, room(object{"agentAliases": aliases(1, 64)}), ""},
		{"alias of 65 chars", roomKind, room(object{"agentAliases": aliases(1, 65)}), "spec.agentAliases[0]"},
	})
}

func TestRoomFixedFields(t *testing.T) {
	runUpdates(t, []updateCase{
		{"room id cannot change", roomKind, room(nil), room(object{"roomID": "!other:example.com"}), "spec.roomID"},
		{"room id kept", roomKind, room(nil), room(object{"paused": true}), ""},
		{"room id kept with a new description", roomKind, room(object{"description": "a"}), room(object{"description": "b"}), ""},
		{"agent changes", roomKind, room(object{"agentRef": agent("a")}), room(object{"agentRef": agent("b")}), ""},
		{"run timeout changes", roomKind, room(object{"runTimeout": "1h"}), room(object{"runTimeout": "2h"}), ""},
		{"run timeout leaves its range on update", roomKind, room(object{"runTimeout": "1h"}), room(object{"runTimeout": "25h"}), "spec.runTimeout"},
		{"aliases grow past the limit on update", roomKind, room(object{"agentAliases": []any{"a"}}), room(object{"agentAliases": []any{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11"}}), "spec.agentAliases"},
	})
}

func TestRuleSpec(t *testing.T) {
	runCreates(t, []createCase{
		{"allow room", ruleKind, rule(nil), ""},
		{"allow user", ruleKind, rule(object{"kind": "User", "value": "@alice:example.com"}), ""},
		{"allow facebook", ruleKind, rule(object{"kind": "Facebook", "value": "1234567890"}), ""},
		{"allow alias", ruleKind, rule(object{"kind": "Alias", "value": "#room:example.com"}), ""},
		{"deny display name", ruleKind, rule(object{"list": "Deny", "kind": "DisplayName", "value": "Alice Example"}), ""},
		{"deny room", ruleKind, rule(object{"list": "Deny"}), ""},
		{"note and preamble", ruleKind, rule(object{"note": "allowed on the page", "preamble": "Hello {{.Name}}"}), ""},
		{"no list", ruleKind, rule(object{"list": nil}), "spec.list"},
		{"unknown list", ruleKind, rule(object{"list": "allow"}), "spec.list"},
		{"no kind", ruleKind, rule(object{"kind": nil}), "spec.kind"},
		{"unknown kind", ruleKind, rule(object{"kind": "Email"}), "spec.kind"},
		{"kind in snake case", ruleKind, rule(object{"kind": "display_name"}), "spec.kind"},
		{"no value", ruleKind, rule(object{"value": nil}), "spec.value"},
		{"empty value", ruleKind, rule(object{"value": ""}), "spec.value"},
		{"allow display name", ruleKind, rule(object{"kind": "DisplayName", "value": "Alice Example"}), "spec"},
		{"display name 128 chars", ruleKind, rule(object{"list": "Deny", "kind": "DisplayName", "value": chars(128)}), ""},
		{"display name 129 chars", ruleKind, rule(object{"list": "Deny", "kind": "DisplayName", "value": chars(129)}), "spec"},
		{"display name of 128 multi-byte chars", ruleKind, rule(object{"list": "Deny", "kind": "DisplayName", "value": strings.Repeat("\u00e9", 128)}), ""},
		{"display name with a leading space", ruleKind, rule(object{"list": "Deny", "kind": "DisplayName", "value": " Alice"}), "spec"},
		{"display name with a trailing newline", ruleKind, rule(object{"list": "Deny", "kind": "DisplayName", "value": "Alice\n"}), "spec"},
		{"display name with inner spaces", ruleKind, rule(object{"list": "Deny", "kind": "DisplayName", "value": "Alice  Example"}), ""},
		{"user with a leading space", ruleKind, rule(object{"kind": "User", "value": " @a:example.com"}), "spec"},
		{"value 256 chars", ruleKind, rule(object{"list": "Deny", "kind": "DisplayName", "value": chars(256)}), "spec.value"},
		{"note 500 chars", ruleKind, rule(object{"note": chars(500)}), ""},
		{"note 501 chars", ruleKind, rule(object{"note": chars(501)}), "spec.note"},
		{"preamble 16384 chars", ruleKind, rule(object{"preamble": chars(16384)}), ""},
		{"preamble 16385 chars", ruleKind, rule(object{"preamble": chars(16385)}), "spec.preamble"},
	})
}

func TestRuleFixedFields(t *testing.T) {
	deny := rule(object{"list": "Deny"})
	runUpdates(t, []updateCase{
		{"list cannot change", ruleKind, rule(nil), merge(rule(nil), object{"list": "Deny"}), "spec.list"},
		{"kind cannot change", ruleKind, rule(object{"kind": "User", "value": "@a:example.com"}), rule(object{"kind": "Alias", "value": "@a:example.com"}), "spec.kind"},
		{"value cannot change", ruleKind, rule(nil), rule(object{"value": "!other:example.com"}), "spec.value"},
		{"note changes", ruleKind, rule(object{"note": "a"}), rule(object{"note": "b"}), ""},
		{"note is added", ruleKind, rule(nil), rule(object{"note": "b"}), ""},
		{"preamble changes", ruleKind, deny, merge(deny, object{"preamble": "Hi"}), ""},
		{"preamble leaves its limit on update", ruleKind, deny, merge(deny, object{"preamble": chars(16385)}), "spec.preamble"},
	})
}

// A table of rule values is judged by policy.ValidateRule and by the API server; they agree.
func TestRuleValueParity(t *testing.T) {
	snake := map[string]string{"User": "user", "Facebook": "facebook", "Room": "room", "Alias": "alias", "DisplayName": "display_name"}
	type tc struct{ list, kind, value string }
	var cases []tc
	values := map[string][]string{
		"User": {
			"@alice:example.com", "@a:b", "@a:b:c", "@a:b:8448", "@:b", "@a", "@a:", "@", "", "a:b", "!a:b", "#a:b", "@a b:c", "@a:b c",
			"@a\t:c", "@a:c\x01", "@a\u00a0:c", "@a:\u2003c", "@a\u2028:c", "@a:\u0085c", "@a:\x1fc", "@\u00e9:example.com", "@a:\u00e9.example",
			"@a:b\u200b", "@" + chars(253), "@a:" + chars(252), "@" + chars(255),
		},
		"Facebook": {
			"1", "1234567890", strings.Repeat("9", 32), strings.Repeat("9", 33), "", "12a", "a12", "1 2", "-1", "+1", "1.5", "\u0661\u0662\u0663", "0",
			"007", "1\n1", "12345678901234567890123456789012",
		},
		"Room": {
			"!abcdefg:example.com", "!abcdefg", "!a:b:c", "!", "!:b", "!a:", "", "abc", "@a:b", "#a:b", "!a b:c", "!a\n:c", "!a:\u00a0b", "!\u00e9:b", "!" + chars(254), "!" + chars(255),
		},
		"Alias": {
			"#room:example.com", "#room", "#a:b:c", "#", "#:b", "#a:", "", "room:example.com", "!a:b", "@a:b", "#a b:c", "#a:\tb", "#" + chars(254),
		},
		"DisplayName": {
			"Alice Example", "A", chars(128), chars(129), strings.Repeat("\u00e9", 128), strings.Repeat("\u00e9", 129), "", "Alice  Example", "a\nb", "a\tb", "\u202eevil", "@a:b", "!a:b",
		},
	}
	for kind, vs := range values {
		for _, v := range vs {
			for _, list := range []string{"Allow", "Deny"} {
				cases = append(cases, tc{list, kind, v})
			}
		}
	}
	c := crdtest.New(t)
	for i, tt := range cases {
		_, policyErr := policy.ValidateRule(strings.ToLower(tt.list), snake[tt.kind], tt.value)
		obj := newObject(ruleKind, c.Namespace, fmt.Sprintf("parity-%d", i), object{"list": tt.list, "kind": tt.kind, "value": tt.value})
		apiErr := c.Client.Create(t.Context(), obj)
		if (policyErr == nil) != (apiErr == nil) {
			t.Errorf("%s %s %q: ValidateRule says %v, the API server says %v", tt.list, tt.kind, tt.value, policyErr, apiErr)
		}
	}
}

// ValidateRule trims a value, the object cannot: a value that is not clean is refused.
func TestRuleValueMustBeClean(t *testing.T) {
	for _, v := range []string{" @a:example.com", "@a:example.com ", "\t@a:example.com", "@a:example.com\n"} {
		r, err := policy.ValidateRule("allow", "user", v)
		if err != nil || r.Value != strings.TrimSpace(v) {
			t.Fatalf("ValidateRule(%q) = %v, %v", v, r, err)
		}
	}
	runCreates(t, []createCase{
		{"user padded left", ruleKind, rule(object{"kind": "User", "value": " @a:example.com"}), "spec"},
		{"user padded right", ruleKind, rule(object{"kind": "User", "value": "@a:example.com "}), "spec"},
		{"facebook padded", ruleKind, rule(object{"kind": "Facebook", "value": "123\n"}), "spec"},
		{"display name padded", ruleKind, rule(object{"list": "Deny", "kind": "DisplayName", "value": "Alice "}), "spec"},
	})
}
