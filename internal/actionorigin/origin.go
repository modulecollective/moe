// Package actionorigin identifies a conversation-requested domain mutation in
// its ordinary journal commit. Selected writers also retain a private before-image
// while publishing that effect, under their existing short repository lock.
package actionorigin

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/trailers"
)

var ErrMissing = errors.New("conversation action: no committed effect")

var ErrConflict = errors.New("conversation action: identity already used for different arguments")
var token = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)

type Origin struct {
	Conversation string
	Turn         string
	Action       string
	Message      string
}

// Substep gives a multi-commit operation stable distinct effect identities while
// retaining the original message authority. Hashing also bounds long action IDs.
func (o *Origin) Substep(name string) *Origin {
	if o == nil {
		return nil
	}
	child := *o
	child.Action = fmt.Sprintf("step-%x", sha256.Sum256([]byte(o.Action+"/"+name)))
	return &child
}

// Bind includes the writer's actual validated arguments, not a caller-supplied
// digest. A nil origin preserves the ordinary CLI/web writer's behavior.
func (o *Origin) Bind(arguments any) (trailers.Block, error) {
	if o == nil {
		return trailers.Block{}, nil
	}
	if !token.MatchString(o.Conversation) || !token.MatchString(o.Turn) || !token.MatchString(o.Action) || !token.MatchString(o.Message) {
		return trailers.Block{}, errors.New("conversation action: invalid origin")
	}
	b, err := json.Marshal(arguments)
	if err != nil {
		return trailers.Block{}, err
	}
	return trailers.Block{Conversation: o.Conversation, ConversationTurn: o.Turn, ConversationAction: o.Turn + "/" + o.Action, ConversationMessage: o.Message, ConversationArguments: fmt.Sprintf("%x", sha256.Sum256(b))}, nil
}

// Receipt identifies the committed result even when the conversation outcome
// checkpoint failed. Domain writers interpret only their own result field.
type Receipt struct {
	Commit        string
	Project       string
	Run           string
	InputAdded    string
	InputAnswered string
	InputCarried  string
	PromotedTo    string
}

// Find must run under the domain writer's repository lock, before reading mutable
// target state. A completed effect remains idempotent after the run is closed.
func Find(root string, bound trailers.Block) (Receipt, bool, error) {
	if bound.ConversationAction == "" {
		return Receipt{}, false, nil
	}
	out, err := git.Output(root, "log", "-2", "--format=%H%x00%(trailers:only,unfold)%x00", "--grep", trailers.GrepPattern("MoE-Conversation-Action", bound.ConversationAction), "--")
	if err != nil {
		return Receipt{}, false, err
	}
	if strings.TrimSpace(out) == "" {
		return Receipt{}, false, nil
	}
	parts := strings.Split(out, "\x00")
	if len(parts) != 3 {
		return Receipt{}, false, errors.New("conversation action: multiple journal receipts")
	}
	fields := map[string]string{}
	for line := range strings.SplitSeq(parts[1], "\n") {
		if key, value, ok := strings.Cut(line, ": "); ok {
			if _, exists := fields[key]; exists {
				return Receipt{}, false, errors.New("conversation action: duplicate receipt trailer")
			}
			fields[key] = value
		}
	}
	if fields["MoE-Conversation"] != bound.Conversation || fields["MoE-Conversation-Turn"] != bound.ConversationTurn || fields["MoE-Conversation-Action"] != bound.ConversationAction || fields["MoE-Conversation-Message"] != bound.ConversationMessage || fields["MoE-Conversation-Arguments"] != bound.ConversationArguments {
		return Receipt{}, false, ErrConflict
	}
	receipt := Receipt{Commit: strings.TrimSpace(parts[0]), Project: fields["MoE-Project"], Run: fields["MoE-Run"], InputAdded: fields["MoE-Input-Added"], InputAnswered: fields["MoE-Input-Answered"], InputCarried: fields["MoE-Input-Carried"], PromotedTo: fields["MoE-Promoted-To"]}
	if bound.ConversationTarget != "" {
		if fields["MoE-Conversation-Target"] != bound.ConversationTarget {
			return Receipt{}, false, ErrConflict
		}
	} else if receipt.Project == "" || receipt.Run == "" {
		return Receipt{}, false, errors.New("conversation action: receipt has no target")
	}
	return receipt, true, nil
}
