package kube

import (
	"cmp"
	"fmt"
	"slices"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/prompt"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// input is everything one build reads.
type input struct {
	instance   string
	base       settings.Values
	connectors []v1alpha1.MatrixConnector
	rooms      []v1alpha1.MatrixRoom
	rules      []v1alpha1.MatrixAccessRule
	// number gives the number of a rule object. A rule whose number cannot be given is built
	// without one (0): a number only names a rule and never decides whether it counts.
	number func(uid string) (int64, error)
}

// output is the result of one build: the data of the snapshot, what was found wrong, and the
// generation that the build saw of each object.
type output struct {
	data        settings.Data
	findings    []Finding
	generations map[ObjectRef]int64
	// rules says which object holds the rule with this number.
	rules map[int64]ObjectRef
	// unnumbered counts the rules that have no number yet because it could not be given.
	unnumbered int
}

func ref(kind Kind, m *metav1.ObjectMeta) ObjectRef {
	return ObjectRef{Kind: kind, Name: m.Name, UID: m.UID}
}

// older orders objects of one identity: the older counts (creation time, then name).
func older(a, b *metav1.ObjectMeta) int {
	if c := a.CreationTimestamp.Compare(b.CreationTimestamp.Time); c != 0 {
		return c
	}
	return cmp.Compare(a.Name, b.Name)
}

// roomVersion is the version of the settings of a room: the object and its generation. A status
// update does not change the generation, so it never makes a form stale.
func roomVersion(m *metav1.ObjectMeta) string { return fmt.Sprintf("%s-%d", m.UID, m.Generation) }

var sampleVars = prompt.NewVars("Example chat", "!example:example.com", "Example Person", "example rule", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

// renders says whether a preamble template renders; the built-in text is used when it does not.
func renders(tmpl string) bool {
	_, err := prompt.RenderPreamble(tmpl, sampleVars)
	return err == nil
}

// build makes the data of a snapshot from the objects. It never fails because of an object: an
// object that is wrong is corrected towards the safe side and reported as a finding, and a rule
// whose number cannot be given is built without one.
func build(in input) output {
	out := output{
		data: settings.Data{
			Connector:        settings.Connector{Values: in.base},
			Rooms:            map[string]store.RoomSettings{},
			RoomVersions:     map[string]string{},
			AgentRights:      map[string]bool{},
			RoomRunTimeouts:  map[string]time.Duration{},
			AgentRunTimeouts: map[string]time.Duration{},
		},
		generations: map[ObjectRef]int64{},
		rules:       map[int64]ObjectRef{},
	}
	buildConnector(&out, in)
	buildRooms(&out, in)
	buildRules(&out, in)
	slices.SortFunc(out.findings, func(a, b Finding) int {
		return cmp.Or(cmp.Compare(a.Object.Kind, b.Object.Kind), cmp.Compare(a.Object.Name, b.Object.Name),
			cmp.Compare(a.Reason, b.Reason), cmp.Compare(a.Group, b.Group))
	})
	return out
}

func buildConnector(out *output, in input) {
	var used *v1alpha1.MatrixConnector
	for i := range in.connectors {
		c := &in.connectors[i]
		out.generations[ref(KindConnector, &c.ObjectMeta)] = c.Generation
		if c.Name == in.instance {
			used = c
			continue
		}
		out.findings = append(out.findings, Finding{Object: ref(KindConnector, &c.ObjectMeta), Reason: v1alpha1.ReasonNotUsed})
	}
	if used == nil {
		return
	}
	self := ref(KindConnector, &used.ObjectMeta)
	finding := func(reason, group string) {
		out.findings = append(out.findings, Finding{Object: self, Reason: reason, Group: group})
	}
	spec, c := used.Spec, &out.data.Connector
	if spec.DefaultAgent != nil {
		c.DefaultAgent = agentName(*spec.DefaultAgent)
	}
	if spec.Preamble != "" {
		if renders(spec.Preamble) {
			c.Preamble = spec.Preamble
		} else {
			finding(v1alpha1.ReasonPreambleInvalid, "")
		}
	}
	if spec.DefaultPolicy != "" {
		c.DefaultPolicy = defaultPolicyOf(spec.DefaultPolicy)
	}
	if spec.GroupTrigger != "" {
		c.GroupTrigger = triggerOf(spec.GroupTrigger)
	}
	if spec.OwnerRoomID != "" {
		c.OwnerRoom = spec.OwnerRoomID
	}
	for _, a := range spec.Agents {
		name := agentName(a.AgentRef)
		out.data.AgentRights[name] = a.MayRequestRooms
		if a.RunTimeout == nil {
			continue
		}
		if validRunTimeout(a.RunTimeout.Duration) {
			out.data.AgentRunTimeouts[name] = a.RunTimeout.Duration
		} else {
			finding(v1alpha1.ReasonLimitsInvalid, "agents")
		}
	}
	applyLimits(&c.Limits, spec, finding)
}

const (
	minRunTimeout = time.Minute
	maxRunTimeout = 24 * time.Hour
)

func validRunTimeout(d time.Duration) bool { return d >= minRunTimeout && d <= maxRunTimeout }

func dur(d *metav1.Duration, to *time.Duration) {
	if d != nil {
		*to = d.Duration
	}
}

func num[T, U ~int | ~int32 | ~int64](v *T, to *U) {
	if v != nil {
		*to = U(*v)
	}
}

// applyLimits sets the limits of the object over the base ones, group by group. A group whose
// values are wrong or contradict each other gets the built-in values of the group.
func applyLimits(l *settings.Limits, spec v1alpha1.MatrixConnectorSpec, finding func(reason, group string)) {
	builtin := settings.DefaultLimits()
	if t := spec.Turns; t != nil {
		g := l.Turns
		dur(t.RunTimeout, &g.RunTimeout)
		num(t.MaxNewSessions, &g.MaxNewSessions)
		num(t.MaxQueuedPerRoom, &g.MaxQueuedPerRoom)
		num(t.MaxInboundChars, &g.MaxInboundChars)
		num(t.ReplyChunkChars, &g.ReplyChunkChars)
		dur(t.MediaMentionWindow, &g.MediaMentionWindow)
		if t.MemoryRule != "" {
			g.MemoryRule = t.MemoryRule
		}
		if validRunTimeout(g.RunTimeout) && g.MaxNewSessions >= 1 && g.MaxQueuedPerRoom >= 1 && g.MaxInboundChars >= 100 &&
			g.ReplyChunkChars >= 100 && g.ReplyChunkChars <= 20000 && g.MediaMentionWindow >= time.Second {
			l.Turns = g
		} else {
			l.Turns = builtin.Turns
			finding(v1alpha1.ReasonLimitsInvalid, "turns")
		}
	}
	if a := spec.AgentLimits; a != nil {
		g := l.Agent
		num(a.SendsPerMinute, &g.SendsPerMinute)
		num(a.RoomChunksPerHour, &g.RoomChunksPerHour)
		num(a.RoomRequestsPerHour, &g.RoomRequestsPerHour)
		num(a.AttachmentRequestsPer10Minutes, &g.AttachmentRequestsPer10Minutes)
		num(a.FilesPerSend, &g.FilesPerSend)
		num(a.ImageMaxBytes, &g.ImageMaxBytes)
		num(a.FileMaxBytes, &g.FileMaxBytes)
		num(a.RoomFileBytesPerHour, &g.RoomFileBytesPerHour)
		if g.SendsPerMinute >= 1 && g.RoomChunksPerHour >= 1 && g.RoomRequestsPerHour >= 1 && g.AttachmentRequestsPer10Minutes >= 1 &&
			g.FilesPerSend >= 1 && g.ImageMaxBytes >= 1 && g.FileMaxBytes >= 1 && g.RoomFileBytesPerHour >= 1 {
			l.Agent = g
		} else {
			l.Agent = builtin.Agent
			finding(v1alpha1.ReasonLimitsInvalid, "agentLimits")
		}
	}
	if m := spec.InboundMedia; m != nil {
		g := l.InboundMedia
		num(m.MaxBytes, &g.MaxBytes)
		num(m.AttachMaxBytes, &g.AttachMaxBytes)
		num(m.ImageMaxEdge, &g.ImageMaxEdge)
		num(m.ImageMaxPixels, &g.ImageMaxPixels)
		if g.MaxBytes >= 1 && g.AttachMaxBytes >= 1 && g.ImageMaxEdge >= 1 && g.ImageMaxPixels >= 1 {
			l.InboundMedia = g
		} else {
			l.InboundMedia = builtin.InboundMedia
			finding(v1alpha1.ReasonLimitsInvalid, "inboundMedia")
		}
	}
	if n := spec.Notes; n != nil {
		g := l.Notes
		num(n.MaxChars, &g.MaxChars)
		num(n.SectionMaxChars, &g.SectionMaxChars)
		// A section is a part of the notes of a room: it cannot be longer than all of them.
		if g.MaxChars >= 100 && g.MaxChars <= 32000 && g.SectionMaxChars >= 100 && g.SectionMaxChars <= 32000 && g.SectionMaxChars <= g.MaxChars {
			l.Notes = g
		} else {
			l.Notes = builtin.Notes
			finding(v1alpha1.ReasonLimitsInvalid, "notes")
		}
	}
	if h := spec.History; h != nil {
		g := l.History
		num(h.RetentionDays, &g.RetentionDays)
		num(h.CrawlMaxEvents, &g.CrawlMaxEvents)
		if g.RetentionDays >= 1 && g.CrawlMaxEvents >= 0 {
			l.History = g
		} else {
			l.History = builtin.History
			finding(v1alpha1.ReasonLimitsInvalid, "history")
		}
	}
}

func buildRooms(out *output, in input) {
	rooms := slices.Clone(in.rooms)
	slices.SortFunc(rooms, func(a, b v1alpha1.MatrixRoom) int { return older(&a.ObjectMeta, &b.ObjectMeta) })
	for i := range rooms {
		r := &rooms[i]
		self := ref(KindRoom, &r.ObjectMeta)
		out.generations[self] = r.Generation
		id := r.Spec.RoomID
		if id == "" {
			continue
		}
		if _, taken := out.data.Rooms[id]; taken {
			out.findings = append(out.findings, Finding{Object: self, Reason: v1alpha1.ReasonDuplicate})
			continue
		}
		rs := store.RoomSettings{
			RoomID: id, AgentsMayInitiate: r.Spec.AgentsMayInitiate, AgentsMaySendFiles: r.Spec.AgentsMaySendFiles,
			AnonymizeNames: r.Spec.AnonymizeNames, Paused: r.Spec.Paused, AgentAliases: slices.Clone(r.Spec.AgentAliases),
			UpdatedAt: r.CreationTimestamp.Time,
		}
		if rs.AgentAliases == nil {
			rs.AgentAliases = []string{}
		}
		if a := r.Spec.AgentRef; a != nil {
			name := agentName(*a)
			rs.Agent = &name
		}
		if r.Spec.Trigger != "" {
			t := triggerOf(r.Spec.Trigger)
			rs.Trigger = &t
		}
		if d := r.Spec.RunTimeout; d != nil {
			if validRunTimeout(d.Duration) {
				out.data.RoomRunTimeouts[id] = d.Duration
			} else {
				out.findings = append(out.findings, Finding{Object: self, Reason: v1alpha1.ReasonLimitsInvalid, Group: "room"})
			}
		}
		out.data.Rooms[id] = rs
		out.data.RoomVersions[id] = roomVersion(&r.ObjectMeta)
	}
}

type ruleKey struct{ list, kind, value string }

func buildRules(out *output, in input) {
	rules := slices.Clone(in.rules)
	slices.SortFunc(rules, func(a, b v1alpha1.MatrixAccessRule) int { return older(&a.ObjectMeta, &b.ObjectMeta) })
	seen := map[ruleKey]bool{}
	for i := range rules {
		r := &rules[i]
		self := ref(KindRule, &r.ObjectMeta)
		list, kind := listOf(r.Spec.List), kindOf(r.Spec.Kind)
		key := ruleKey{list, kind, r.Spec.Value}
		// An allow rule that is being deleted lets nobody in any more, as if it were gone; a deny
		// rule keeps refusing until it is.
		if r.DeletionTimestamp != nil && list == "allow" {
			continue
		}
		out.generations[self] = r.Generation
		if r.Spec.Value == "" {
			continue
		}
		if seen[key] {
			out.findings = append(out.findings, Finding{Object: self, Reason: v1alpha1.ReasonDuplicate})
			continue
		}
		seen[key] = true
		n, err := in.number(string(r.UID))
		if err != nil {
			n = 0
			out.unnumbered++
		}
		rule := store.AccessRule{ID: n, List: list, Kind: kind, Value: r.Spec.Value, CreatedAt: r.CreationTimestamp.Time}
		if r.Spec.Note != "" {
			note := r.Spec.Note
			rule.Note = &note
		}
		if r.Spec.Preamble != "" {
			if renders(r.Spec.Preamble) {
				p := r.Spec.Preamble
				rule.Preamble = &p
			} else {
				out.findings = append(out.findings, Finding{Object: self, Reason: v1alpha1.ReasonPreambleInvalid})
			}
		}
		out.data.Rules = append(out.data.Rules, rule)
		if n != 0 {
			out.rules[n] = self
		}
	}
}
