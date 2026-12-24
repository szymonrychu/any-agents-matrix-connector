// Package kube is the settings.Store whose configuration lives in the cluster objects of
// api/v1alpha1: one MatrixConnector (the one named like the instance), a MatrixRoom per chat with
// settings and a MatrixAccessRule per rule.
package kube

import (
	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

// The enums are CamelCase in the objects and lower case in the store. This file is the only place
// that converts, both ways. A value that this version does not know (a newer CRD, a hand-made
// object) never widens access: ...Of turns it into the safe side, and ...ToStore refuses it.

var policies = map[v1alpha1.Policy]string{v1alpha1.PolicyAllow: "allow", v1alpha1.PolicyDeny: "deny"}

var triggers = map[v1alpha1.Trigger]string{v1alpha1.TriggerAll: "all", v1alpha1.TriggerMention: "mention"}

var kinds = map[v1alpha1.RuleKind]string{
	v1alpha1.RuleKindUser: "user", v1alpha1.RuleKindFacebook: "facebook", v1alpha1.RuleKindRoom: "room",
	v1alpha1.RuleKindAlias: "alias", v1alpha1.RuleKindDisplayName: "display_name",
}

// unknownKind is the kind of a rule that names a kind this version does not know: no kind of the
// policy has this name, so the rule matches nobody.
const unknownKind = "unknown"

func invert[K ~string](m map[K]string) map[string]K {
	out := make(map[string]K, len(m))
	for k, v := range m {
		out[v] = k
	}
	return out
}

var (
	policiesBack = invert(policies)
	triggersBack = invert(triggers)
	kindsBack    = invert(kinds)
)

func policyToStore(v v1alpha1.Policy) (string, bool)   { s, ok := policies[v]; return s, ok }
func triggerToStore(v v1alpha1.Trigger) (string, bool) { s, ok := triggers[v]; return s, ok }
func kindToStore(v v1alpha1.RuleKind) (string, bool)   { s, ok := kinds[v]; return s, ok }

func policyFromStore(s string) (v1alpha1.Policy, bool)   { v, ok := policiesBack[s]; return v, ok }
func triggerFromStore(s string) (v1alpha1.Trigger, bool) { v, ok := triggersBack[s]; return v, ok }
func kindFromStore(s string) (v1alpha1.RuleKind, bool)   { v, ok := kindsBack[s]; return v, ok }

// defaultPolicyOf is the default policy for a sender no rule matches; unknown means deny.
func defaultPolicyOf(v v1alpha1.Policy) string {
	if s, ok := policyToStore(v); ok {
		return s
	}
	return "deny"
}

// listOf is the list of a rule; an unknown list is a deny rule.
func listOf(v v1alpha1.Policy) string { return defaultPolicyOf(v) }

// triggerOf is the trigger of a room or of groups; unknown means mention, the narrower one.
func triggerOf(v v1alpha1.Trigger) string {
	if s, ok := triggerToStore(v); ok {
		return s
	}
	return "mention"
}

// kindOf is the kind of a rule; an unknown kind matches nobody.
func kindOf(v v1alpha1.RuleKind) string {
	if s, ok := kindToStore(v); ok {
		return s
	}
	return unknownKind
}

// An agent is namespace/name in the store and {namespace, name} in the objects. Text that is
// neither cannot be stored in an object; it becomes the reference unusableRef, which no agent has
// and which reads back as a name that is no namespace/name, so a room with such an agent stays
// silent and never falls back to the default agent.
var unusableRef = v1alpha1.AgentRef{Namespace: "unusable", Name: "unusable"}

// unusableAgent is what unusableRef reads back as: it has no name, so no agent is used.
const unusableAgent = "unusable/"

func refOf(agent string) v1alpha1.AgentRef {
	ref, err := contract.ParseAgentRef(agent)
	if err != nil {
		return unusableRef
	}
	return v1alpha1.AgentRef{Namespace: ref.Namespace, Name: ref.Name}
}

func agentName(a v1alpha1.AgentRef) string {
	if a == unusableRef {
		return unusableAgent
	}
	return a.Namespace + "/" + a.Name
}
