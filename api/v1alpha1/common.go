package v1alpha1

// Policy is the answer of an access list, and the default for a sender no rule matches.
//
// +kubebuilder:validation:Enum=Allow;Deny
type Policy string

// The values of Policy.
const (
	PolicyAllow Policy = "Allow"
	PolicyDeny  Policy = "Deny"
)

// Trigger is when the bot answers in a chat.
//
// +kubebuilder:validation:Enum=All;Mention
type Trigger string

// The values of Trigger.
const (
	TriggerAll     Trigger = "All"
	TriggerMention Trigger = "Mention"
)

// RuleKind is what a MatrixAccessRule value names.
//
// +kubebuilder:validation:Enum=User;Facebook;Room;Alias;DisplayName
type RuleKind string

// The values of RuleKind.
const (
	RuleKindUser        RuleKind = "User"
	RuleKindFacebook    RuleKind = "Facebook"
	RuleKindRoom        RuleKind = "Room"
	RuleKindAlias       RuleKind = "Alias"
	RuleKindDisplayName RuleKind = "DisplayName"
)

// ChatKind is what the connector knows a chat to be.
//
// +kubebuilder:validation:Enum=Direct;Group;Matrix;Infrastructure
type ChatKind string

// The values of ChatKind.
const (
	ChatKindDirect         ChatKind = "Direct"
	ChatKindGroup          ChatKind = "Group"
	ChatKindMatrix         ChatKind = "Matrix"
	ChatKindInfrastructure ChatKind = "Infrastructure"
)

// Membership is the bot's membership of a chat.
//
// +kubebuilder:validation:Enum=Join;Invite;Leave
type Membership string

// The values of Membership.
const (
	MembershipJoin   Membership = "Join"
	MembershipInvite Membership = "Invite"
	MembershipLeave  Membership = "Leave"
)

// AgentSource is where the effective agent of a room comes from.
//
// +kubebuilder:validation:Enum=Room;Connector;None
type AgentSource string

// The values of AgentSource.
const (
	AgentSourceRoom      AgentSource = "Room"
	AgentSourceConnector AgentSource = "Connector"
	AgentSourceNone      AgentSource = "None"
)

// RunTimeoutSource is where the effective time limit of a turn comes from.
//
// +kubebuilder:validation:Enum=Room;Agent;Connector;BuiltIn
type RunTimeoutSource string

// The values of RunTimeoutSource.
const (
	RunTimeoutSourceRoom      RunTimeoutSource = "Room"
	RunTimeoutSourceAgent     RunTimeoutSource = "Agent"
	RunTimeoutSourceConnector RunTimeoutSource = "Connector"
	RunTimeoutSourceBuiltIn   RunTimeoutSource = "BuiltIn"
)

// TurnOutcome is how the last turn of a room ended.
//
// +kubebuilder:validation:Enum=Done;Failed
type TurnOutcome string

// The values of TurnOutcome.
const (
	TurnOutcomeDone   TurnOutcome = "Done"
	TurnOutcomeFailed TurnOutcome = "Failed"
)

// The condition types of the three kinds.
const (
	ConditionReady             = "Ready"
	ConditionConfigValid       = "ConfigValid"
	ConditionMatrixConnected   = "MatrixConnected"
	ConditionKagentReachable   = "KagentReachable"
	ConditionBridgeConnected   = "BridgeConnected"
	ConditionAccessAllowed     = "AccessAllowed"
	ConditionAgentReady        = "AgentReady"
	ConditionLastTurnSucceeded = "LastTurnSucceeded"
)

// The condition reasons. Each reason is one string whatever the condition, so a reason that two
// conditions share (AgentNotReady, KagentUnavailable, PreambleInvalid, Duplicate) is one constant.
const (
	// Ready of all three kinds.
	ReasonReady           = "Ready"
	ReasonActive          = "Active"
	ReasonDuplicate       = "Duplicate"
	ReasonPreambleInvalid = "PreambleInvalid"

	// Ready of a MatrixConnector.
	ReasonConfigInvalid     = "ConfigInvalid"
	ReasonMatrixUnavailable = "MatrixUnavailable"
	ReasonKagentUnavailable = "KagentUnavailable"
	ReasonNotUsed           = "NotUsed"

	// The reasons of a condition that is True and has none of its own.
	ReasonValid     = "Valid"
	ReasonConnected = "Connected"
	ReasonReachable = "Reachable"
	ReasonAllowed   = "Allowed"
	ReasonSucceeded = "Succeeded"

	// ConfigValid, MatrixConnected, KagentReachable and BridgeConnected of a MatrixConnector.
	ReasonLimitsInvalid = "LimitsInvalid"
	ReasonSyncStale     = "SyncStale"
	ReasonUnavailable   = "Unavailable"
	ReasonNotConfigured = "NotConfigured"

	// Ready of a MatrixRoom.
	ReasonPaused         = "Paused"
	ReasonNoAgent        = "NoAgent"
	ReasonAgentNotReady  = "AgentNotReady"
	ReasonAccessDenied   = "AccessDenied"
	ReasonNotJoined      = "NotJoined"
	ReasonRoomUnknown    = "RoomUnknown"
	ReasonEncrypted      = "Encrypted"
	ReasonInfrastructure = "Infrastructure"

	// AccessAllowed of a MatrixRoom.
	ReasonRuleDenies = "RuleDenies"
	ReasonNoRule     = "NoRule"

	// AgentReady of a MatrixRoom (NoAgent, AgentNotReady and KagentUnavailable are above).
	ReasonAgentMissing = "AgentMissing"

	// LastTurnSucceeded of a MatrixRoom.
	ReasonTimedOut        = "TimedOut"
	ReasonCancelled       = "Cancelled"
	ReasonTurnFailed      = "TurnFailed"
	ReasonRejected        = "Rejected"
	ReasonSessionGone     = "SessionGone"
	ReasonSessionLocked   = "SessionLocked"
	ReasonQuestionExpired = "QuestionExpired"
	ReasonOther           = "Other"
	ReasonNoTurnYet       = "NoTurnYet"
)

// AgentRef names a kagent agent. Namespace and name are as contract.ParseAgentRef reads them: a DNS
// label of 1 to 63 characters each.
type AgentRef struct {
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	Namespace string `json:"namespace"`
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`
	Name string `json:"name"`
}
