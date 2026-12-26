package objects

import (
	"cmp"
	"context"
	"slices"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/szymonrychu/any-agents-matrix-connector/api/v1alpha1"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/prompt"
)

// The reasons of Accepted that the build finds.
const (
	reasonInvalidPrompt     = "InvalidPrompt"
	reasonConnectorNotFound = "ConnectorNotFound"
	reasonDuplicate         = "Duplicate"
	reasonSecretNotFound    = "SecretNotFound"

	reasonConnectorNotAccepted = "ConnectorNotAccepted"
)

// view is one snapshot.
type view struct {
	connectors []contract.Connector  // sorted by namespace and name
	rooms      []contract.Room       // the usable ones, sorted by namespace and name
	problems   map[types.UID]verdict // why an object is refused

	connectorNames, roomNames map[types.NamespacedName]bool
}

func key(o metav1.Object) types.NamespacedName {
	return types.NamespacedName{Namespace: o.GetNamespace(), Name: o.GetName()}
}

func byName(a, b metav1.Object) int {
	return cmp.Or(cmp.Compare(a.GetNamespace(), b.GetNamespace()), cmp.Compare(a.GetName(), b.GetName()))
}

// build makes a snapshot. It fails only when a Secret cannot be asked for.
func (s *Store) build(ctx context.Context, connectors []v1alpha1.AgentMatrixConnector, rooms []v1alpha1.AgentMatrixRoom) (*view, error) {
	v := &view{
		problems:       map[types.UID]verdict{},
		connectorNames: map[types.NamespacedName]bool{}, roomNames: map[types.NamespacedName]bool{},
	}
	slices.SortFunc(connectors, func(a, b v1alpha1.AgentMatrixConnector) int { return byName(&a, &b) })
	specs := map[types.NamespacedName]v1alpha1.AgentMatrixConnectorSpec{}
	refused := map[types.NamespacedName]verdict{}
	for i := range connectors {
		c := &connectors[i]
		v.connectorNames[key(c)] = true
		specs[key(c)] = c.Spec
		if _, err := prompt.Compile(prompt.Sources{Start: c.Spec.StartPrompt, Followup: c.Spec.FollowupPrompt, Reply: c.Spec.ReplyPrompt, File: c.Spec.FilePrompt}); err != nil {
			v.problems[c.UID] = verdict{reasonInvalidPrompt, err.Error()}
		}
		ref := c.Spec.AccessTokenSecretRef
		token, err := s.secret(ctx, c.Namespace, ref.Name, ref.Key)
		if err != nil {
			return nil, err
		}
		if token == "" {
			if _, ok := v.problems[c.UID]; !ok {
				v.problems[c.UID] = verdict{reasonSecretNotFound, "no access token in Secret " + ref.Name + ", key " + ref.Key}
			}
		}
		if p, ok := v.problems[c.UID]; ok {
			refused[key(c)] = p
			continue
		}
		out := contract.Connector{Namespace: c.Namespace, Name: c.Name, HomeserverURL: c.Spec.HomeserverURL,
			UserID: c.Spec.UserID, AccessToken: config.Secret(token), Owners: c.Spec.Owners}
		if b := c.Spec.Bridge; b != nil {
			out.BotIDs, out.SelfIDs = b.BotIDs, b.SelfIDs
		}
		v.connectors = append(v.connectors, out)
	}

	// The older of two rooms comes first and counts.
	slices.SortFunc(rooms, func(a, b v1alpha1.AgentMatrixRoom) int {
		return cmp.Or(a.CreationTimestamp.Compare(b.CreationTimestamp.Time), byName(&a, &b))
	})
	type chat struct {
		connector types.NamespacedName
		roomID    string
	}
	taken := map[chat]bool{}
	for i := range rooms {
		r := &rooms[i]
		v.roomNames[key(r)] = true
		ref := types.NamespacedName{Namespace: r.Namespace, Name: string(r.Spec.ConnectorRef)}
		con, found := specs[ref]
		notAccepted, isRefused := refused[ref]
		// The prompts of a refused connector are its own problem, not one of the room.
		if isRefused {
			con = v1alpha1.AgentMatrixConnectorSpec{}
		}
		start := cmp.Or(r.Spec.StartPrompt, con.StartPrompt, prompt.DefaultStart)
		followup := cmp.Or(r.Spec.FollowupPrompt, con.FollowupPrompt, prompt.DefaultFollowup)
		reply := cmp.Or(r.Spec.ReplyPrompt, con.ReplyPrompt, prompt.DefaultReply)
		file := cmp.Or(r.Spec.FilePrompt, con.FilePrompt, prompt.DefaultFile)
		where := chat{ref, r.Spec.RoomID}
		duplicate := taken[where]
		taken[where] = true
		if _, err := prompt.Compile(prompt.Sources{Start: start, Followup: followup, Reply: reply, File: file}); err != nil {
			v.problems[r.UID] = verdict{reasonInvalidPrompt, err.Error()}
		} else if !found {
			v.problems[r.UID] = verdict{reasonConnectorNotFound, "there is no AgentMatrixConnector " + ref.Name}
		} else if isRefused {
			v.problems[r.UID] = verdict{reasonConnectorNotAccepted,
				"AgentMatrixConnector " + ref.Name + " is not accepted: " + notAccepted.reason + ": " + notAccepted.message}
		} else if duplicate {
			v.problems[r.UID] = verdict{reasonDuplicate, "an older AgentMatrixRoom has the same connectorRef and roomID"}
		} else {
			v.rooms = append(v.rooms, contract.Room{
				Namespace: r.Namespace, Name: r.Name, Connector: ref.Name,
				RoomID: r.Spec.RoomID, PoolRef: string(r.Spec.PoolRef),
				MentionOnly: r.Spec.Trigger == v1alpha1.TriggerMention, AllowedSenders: r.Spec.AllowedSenders,
				StartPrompt: start, FollowupPrompt: followup, ReplyPrompt: reply, FilePrompt: file,
				MentionWords: policy.NormalizeWords(r.Spec.MentionWords),
				Allowed:      contract.Allowed{Slash: r.Spec.EnableSlashCommands, At: r.Spec.EnableAtCommands, Excl: r.Spec.EnableExclCommands},
				Created:      r.CreationTimestamp.Time,
			})
		}
	}
	slices.SortFunc(v.rooms, func(a, b contract.Room) int {
		return cmp.Or(cmp.Compare(a.Namespace, b.Namespace), cmp.Compare(a.Name, b.Name))
	})
	return v, nil
}
