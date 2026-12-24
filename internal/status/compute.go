package status

import (
	"net/url"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/roomops"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings/kube"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// cond is one wanted condition.
type cond struct {
	Type, Reason, Message string
	Status                metav1.ConditionStatus
}

func ok(typ, reason, msg string) cond  { return cond{typ, reason, msg, metav1.ConditionTrue} }
func bad(typ, reason, msg string) cond { return cond{typ, reason, msg, metav1.ConditionFalse} }
func unk(typ, reason, msg string) cond { return cond{typ, reason, msg, metav1.ConditionUnknown} }

// merge puts the wanted conditions into old: a condition keeps its transition time while its status
// holds, and one that is not wanted any more goes.
func merge(old []metav1.Condition, want []cond, gen int64, now time.Time) []metav1.Condition {
	out := append([]metav1.Condition(nil), old...)
	keep := map[string]bool{}
	for _, c := range want {
		keep[c.Type] = true
		meta.SetStatusCondition(&out, metav1.Condition{Type: c.Type, Status: c.Status, Reason: c.Reason, Message: c.Message,
			ObservedGeneration: gen, LastTransitionTime: metav1.NewTime(now.Truncate(time.Second))})
	}
	for _, c := range old {
		if !keep[c.Type] {
			meta.RemoveStatusCondition(&out, c.Type)
		}
	}
	return out
}

// probes is what the working process knows of the outside, refreshed every 30 seconds.
type probes struct {
	kagentOK bool
	agents   map[string]bool // ref -> ready
	bridge   string          // "", "connected", "unavailable"; "" without a bridge
}

// world is everything one round reads.
type world struct {
	obs      kube.Observed
	probes   probes
	chats    map[string]store.Room
	waiting  map[string][]roomops.Waiting
	requests int
	lastRuns map[string]store.Run
	syncAt   time.Time
	window   time.Duration
	now      time.Time
	pageURL  string
	version  string
	instance string
	findings map[kube.ObjectRef][]kube.Finding
	numbers  map[int64]string // rule number -> object name
	rooms    []v1alpha1.MatrixRoom
	rules    []v1alpha1.MatrixAccessRule
}

func (w *world) has(ref kube.ObjectRef, reason string) (kube.Finding, bool) {
	for _, f := range w.findings[ref] {
		if f.Reason == reason {
			return f, true
		}
	}
	return kube.Finding{}, false
}

func ref(kind kube.Kind, m *metav1.ObjectMeta) kube.ObjectRef {
	return kube.ObjectRef{Kind: kind, Name: m.Name, UID: m.UID}
}

var runReasons = map[string]string{
	"timeout": v1alpha1.ReasonTimedOut, "cancelled": v1alpha1.ReasonCancelled, "turn_failed": v1alpha1.ReasonTurnFailed,
	"rejected": v1alpha1.ReasonRejected, "session_gone": v1alpha1.ReasonSessionGone, "session_locked": v1alpha1.ReasonSessionLocked,
	"question_expired": v1alpha1.ReasonQuestionExpired,
}

func chatKind(k *string) v1alpha1.ChatKind {
	if k == nil {
		return ""
	}
	switch *k {
	case "dm":
		return v1alpha1.ChatKindDirect
	case "group":
		return v1alpha1.ChatKindGroup
	case "matrix":
		return v1alpha1.ChatKindMatrix
	case "infrastructure":
		return v1alpha1.ChatKindInfrastructure
	}
	return ""
}

func membership(m string) v1alpha1.Membership {
	switch m {
	case "join":
		return v1alpha1.MembershipJoin
	case "invite":
		return v1alpha1.MembershipInvite
	case "leave":
		return v1alpha1.MembershipLeave
	}
	return ""
}

func agentRef(s string) *v1alpha1.AgentRef {
	a, err := contract.ParseAgentRef(s)
	if err != nil {
		return nil
	}
	return &v1alpha1.AgentRef{Namespace: a.Namespace, Name: a.Name}
}

// roomStatus is the whole status of a MatrixRoom whose spec the snapshot has at generation gen.
func (w *world) roomStatus(r *v1alpha1.MatrixRoom, gen int64) v1alpha1.MatrixRoomStatus {
	self := ref(kube.KindRoom, &r.ObjectMeta)
	id := r.Spec.RoomID
	snap := w.obs.Snapshot
	chat, known := w.chats[id]
	st := v1alpha1.MatrixRoomStatus{ObservedGeneration: gen, PageURL: w.pageURL + "rooms/" + pathEscape(id)}
	if known {
		st.Chat = &v1alpha1.ChatStatus{Kind: chatKind(chat.Kind), Membership: membership(chat.Membership), Encrypted: chat.Encrypted, MessageRequest: chat.MessageRequest}
	}
	rs := snap.Room(id)
	agent, hasAgent := snap.EffectiveAgent(id)
	eff := &v1alpha1.EffectiveStatus{AgentSource: v1alpha1.AgentSourceNone}
	switch {
	case !hasAgent:
	case rs.Agent != nil && *rs.Agent != "":
		eff.AgentSource = v1alpha1.AgentSourceRoom
	default:
		eff.AgentSource = v1alpha1.AgentSourceConnector
	}
	if hasAgent {
		eff.AgentRef = agentRef(agent)
	}
	kind := ""
	if chat.Kind != nil {
		kind = *chat.Kind
	}
	group := snap.Connector().GroupTrigger
	if policy.EffectiveTrigger(kind, chat.MemberCount, rs.Trigger, group) == "all" {
		eff.Trigger = v1alpha1.TriggerAll
	} else {
		eff.Trigger = v1alpha1.TriggerMention
	}
	eff.RunTimeout = &metav1.Duration{Duration: snap.RunTimeout(id, agent)}
	eff.RunTimeoutSource = map[string]v1alpha1.RunTimeoutSource{"room": v1alpha1.RunTimeoutSourceRoom, "agent": v1alpha1.RunTimeoutSourceAgent,
		"connector": v1alpha1.RunTimeoutSourceConnector, "builtin": v1alpha1.RunTimeoutSourceBuiltIn}[snap.RunTimeoutSource(id, agent)]
	st.Effective = eff

	subject := roomops.RoomSubject(chat)
	subject.RoomID = id
	d := policy.Evaluate(subject, policy.RulesOf(snap), snap.Connector().DefaultPolicy)
	access := ok(v1alpha1.ConditionAccessAllowed, v1alpha1.ReasonAllowed, "People may write to this chat.")
	if !d.Allowed {
		access = bad(v1alpha1.ConditionAccessAllowed, v1alpha1.ReasonNoRule, "No rule lets this chat in.")
		if d.Source == policy.SourceRule {
			name := w.numbers[d.RuleID]
			if name == "" {
				name = "a rule"
			}
			access = bad(v1alpha1.ConditionAccessAllowed, v1alpha1.ReasonRuleDenies, "Blocked by "+name+".")
		} else if slices.ContainsFunc(snap.Rules(), func(r store.AccessRule) bool {
			return r.List == "allow" && (r.Kind == "user" || r.Kind == "facebook")
		}) {
			access = ok(v1alpha1.ConditionAccessAllowed, v1alpha1.ReasonAllowed, "Only people with their own allow rule are answered.")
		}
	}
	agentCond := ok(v1alpha1.ConditionAgentReady, v1alpha1.ReasonReady, "The agent "+agent+" is ready.")
	switch ready, exists := w.probes.agents[agent]; {
	case !hasAgent:
		agentCond = bad(v1alpha1.ConditionAgentReady, v1alpha1.ReasonNoAgent, "No agent is set for this chat and the connector has no default agent.")
	case !w.probes.kagentOK:
		agentCond = unk(v1alpha1.ConditionAgentReady, v1alpha1.ReasonKagentUnavailable, "kagent cannot be reached.")
	case !exists:
		agentCond = bad(v1alpha1.ConditionAgentReady, v1alpha1.ReasonAgentMissing, "The agent "+agent+" does not exist in kagent.")
	case !ready:
		agentCond = bad(v1alpha1.ConditionAgentReady, v1alpha1.ReasonAgentNotReady, "The agent "+agent+" is not ready.")
	}

	var rd cond
	switch _, dup := w.has(self, v1alpha1.ReasonDuplicate); {
	case dup:
		rd = bad(v1alpha1.ConditionReady, v1alpha1.ReasonDuplicate, "An older MatrixRoom has the same roomID.")
	case !known:
		rd = bad(v1alpha1.ConditionReady, v1alpha1.ReasonRoomUnknown, "The connector has not seen this chat.")
	case chat.Encrypted:
		rd = bad(v1alpha1.ConditionReady, v1alpha1.ReasonEncrypted, "Encrypted chats cannot be read.")
	case chatKind(chat.Kind) == v1alpha1.ChatKindInfrastructure:
		rd = bad(v1alpha1.ConditionReady, v1alpha1.ReasonInfrastructure, "This is a system chat.")
	case chat.Membership != "join":
		rd = bad(v1alpha1.ConditionReady, v1alpha1.ReasonNotJoined, "The bot is not in this chat.")
	case rs.Paused:
		rd = bad(v1alpha1.ConditionReady, v1alpha1.ReasonPaused, "The chat is paused; messages are kept and not answered.")
	case access.Status == metav1.ConditionFalse:
		rd = bad(v1alpha1.ConditionReady, v1alpha1.ReasonAccessDenied, access.Message)
	case !hasAgent:
		rd = bad(v1alpha1.ConditionReady, v1alpha1.ReasonNoAgent, agentCond.Message)
	case agentCond.Status == metav1.ConditionFalse:
		rd = bad(v1alpha1.ConditionReady, v1alpha1.ReasonAgentNotReady, agentCond.Message)
	case agentCond.Status == metav1.ConditionUnknown:
		rd = unk(v1alpha1.ConditionReady, v1alpha1.ReasonKagentUnavailable, agentCond.Message)
	default:
		rd = ok(v1alpha1.ConditionReady, v1alpha1.ReasonReady, "Messages are answered by "+agent+".")
	}

	turn := unk(v1alpha1.ConditionLastTurnSucceeded, v1alpha1.ReasonNoTurnYet, "No turn has ended yet.")
	if run, has := w.lastRuns[id]; has && run.FinishedAt != nil {
		lt := &v1alpha1.LastTurnStatus{Outcome: v1alpha1.TurnOutcomeDone, AgentRef: agentRef(run.Agent),
			FinishedAt: &metav1.Time{Time: run.FinishedAt.UTC().Truncate(time.Second)}}
		turn = ok(v1alpha1.ConditionLastTurnSucceeded, v1alpha1.ReasonSucceeded, "The last turn ended well.")
		if run.Status == "failed" {
			lt.Outcome, lt.Reason = v1alpha1.TurnOutcomeFailed, v1alpha1.ReasonOther
			if run.Reason != nil {
				if r, known := runReasons[*run.Reason]; known {
					lt.Reason = r
				}
			}
			turn = bad(v1alpha1.ConditionLastTurnSucceeded, lt.Reason, "The last turn failed: "+strings.ToLower(lt.Reason)+".")
		}
		st.LastTurn = lt
	}
	st.Conditions = []metav1.Condition{}
	st.Conditions = merge(r.Status.Conditions, []cond{rd, access, agentCond, turn}, gen, w.now)
	return st
}

func pathEscape(s string) string { return url.PathEscape(s) }

// ruleStatus is the whole status of a MatrixAccessRule.
func (w *world) ruleStatus(r *v1alpha1.MatrixAccessRule, gen int64) v1alpha1.MatrixAccessRuleStatus {
	self := ref(kube.KindRule, &r.ObjectMeta)
	st := v1alpha1.MatrixAccessRuleStatus{ObservedGeneration: gen, RuleID: r.Status.RuleID}
	if n := w.obs.RuleNumbers[self]; n != 0 {
		st.RuleID = n
	}
	c := ok(v1alpha1.ConditionReady, v1alpha1.ReasonActive, "The rule is in use.")
	if _, dup := w.has(self, v1alpha1.ReasonDuplicate); dup {
		c = bad(v1alpha1.ConditionReady, v1alpha1.ReasonDuplicate, "An older rule has the same list, kind and value.")
	} else if _, inv := w.has(self, v1alpha1.ReasonPreambleInvalid); inv {
		c = bad(v1alpha1.ConditionReady, v1alpha1.ReasonPreambleInvalid, "The rule works; its preamble does not render and is not used.")
	}
	st.Conditions = merge(r.Status.Conditions, []cond{c}, gen, w.now)
	return st
}

// connectorStatus is the whole status of a MatrixConnector.
func (w *world) connectorStatus(c *v1alpha1.MatrixConnector, gen int64) v1alpha1.MatrixConnectorStatus {
	self := ref(kube.KindConnector, &c.ObjectMeta)
	st := v1alpha1.MatrixConnectorStatus{ObservedGeneration: gen, Version: w.version, PageURL: w.pageURL}
	if _, unused := w.has(self, v1alpha1.ReasonNotUsed); unused {
		st.Conditions = merge(c.Status.Conditions, []cond{bad(v1alpha1.ConditionReady, v1alpha1.ReasonNotUsed,
			"Only the object named "+w.instance+" is used.")}, gen, w.now)
		return st
	}
	snap := w.obs.Snapshot
	counts := &v1alpha1.RoomCounts{Known: int32(len(w.chats))}
	for i := range w.rooms {
		r := &w.rooms[i]
		if _, dup := w.has(ref(kube.KindRoom, &r.ObjectMeta), v1alpha1.ReasonDuplicate); dup || r.Spec.RoomID == "" {
			continue
		}
		counts.Configured++
		if snap.Room(r.Spec.RoomID).Paused {
			counts.Paused++
		}
	}
	rules := policy.RulesOf(snap)
	for id, chat := range w.chats {
		allowed := policy.Evaluate(roomops.RoomSubject(chat), rules, snap.Connector().DefaultPolicy).Allowed
		if roomops.NeedsYou(chat, allowed, len(w.waiting[id])) {
			counts.NeedYou++
		}
	}
	st.Rooms, st.PendingRequests, st.AccessRules = counts, int32(w.requests), int32(len(snap.Rules()))

	valid := ok(v1alpha1.ConditionConfigValid, v1alpha1.ReasonValid, "The configuration is valid.")
	if _, inv := w.has(self, v1alpha1.ReasonPreambleInvalid); inv {
		valid = bad(v1alpha1.ConditionConfigValid, v1alpha1.ReasonPreambleInvalid, "The preamble does not render; the built-in text is used.")
	}
	if f, inv := w.has(self, v1alpha1.ReasonLimitsInvalid); inv {
		valid = bad(v1alpha1.ConditionConfigValid, v1alpha1.ReasonLimitsInvalid, "Limits of "+f.Group+" are invalid; the built-in values are used.")
	}
	matrix := ok(v1alpha1.ConditionMatrixConnected, v1alpha1.ReasonConnected, "The last sync is recent.")
	if w.syncAt.IsZero() || w.now.Sub(w.syncAt) > w.window {
		matrix = bad(v1alpha1.ConditionMatrixConnected, v1alpha1.ReasonSyncStale, "There was no good sync within "+w.window.String()+".")
	}
	kagent := ok(v1alpha1.ConditionKagentReachable, v1alpha1.ReasonReachable, "kagent answers.")
	if !w.probes.kagentOK {
		kagent = bad(v1alpha1.ConditionKagentReachable, v1alpha1.ReasonUnavailable, "kagent cannot be reached.")
	}
	var bridge cond
	switch w.probes.bridge {
	case "":
		bridge = bad(v1alpha1.ConditionBridgeConnected, v1alpha1.ReasonNotConfigured, "No bridge is configured.")
	case "connected":
		bridge = ok(v1alpha1.ConditionBridgeConnected, v1alpha1.ReasonConnected, "The bridge answers.")
	default:
		bridge = bad(v1alpha1.ConditionBridgeConnected, v1alpha1.ReasonUnavailable, "The bridge cannot be reached.")
	}
	rd := ok(v1alpha1.ConditionReady, v1alpha1.ReasonReady, "Connected to Matrix and kagent.")
	switch {
	case matrix.Status != metav1.ConditionTrue:
		rd = bad(v1alpha1.ConditionReady, v1alpha1.ReasonMatrixUnavailable, matrix.Message)
	case kagent.Status != metav1.ConditionTrue:
		rd = bad(v1alpha1.ConditionReady, v1alpha1.ReasonKagentUnavailable, kagent.Message)
	case valid.Status != metav1.ConditionTrue:
		rd = bad(v1alpha1.ConditionReady, v1alpha1.ReasonConfigInvalid, valid.Message)
	}
	st.Conditions = merge(c.Status.Conditions, []cond{rd, valid, matrix, kagent, bridge}, gen, w.now)
	return st
}
