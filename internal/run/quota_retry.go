package run

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"time"
)

// ExitQuotaDeferred identifies a clock ride that yielded without a failure.
// It crosses both local process exits and Rex's recorded exit status.
const ExitQuotaDeferred = 76

// QuotaTarget records the stage actually selected at admission. It contains
// scheduling evidence only, never the provider response or authentication.
type QuotaTarget struct {
	Project string `json:"project"`
	Run     string `json:"run"`
	Stage   string `json:"stage"`
	Backend string `json:"backend"`
	Model   string `json:"model,omitempty"`
	Reason  string `json:"reason"`
}

// QuotaRetry is a harness-authored journal event. A nonempty token installs
// or updates one ride obligation; Resolves names
// only tokens observed by the invocation on entry. Replacing a token never grants stage execution.
type QuotaRetry struct {
	// Survey marked a retired pulse survey's admission. Nothing acts on
	// it, but Fingerprint hashes it: a resolution recorded against an old
	// survey retry matches only with the field read back.
	Survey    bool          `json:"survey,omitempty"`
	Project   string        `json:"project"`
	Token     string        `json:"token,omitempty"`
	NotBefore time.Time     `json:"not_before,omitzero"`
	Targets   []QuotaTarget `json:"targets,omitempty"`
	// Resolves pins the observed version too: a concurrent update of the
	// same run's aggregate must survive an older resolution.
	Resolves map[string]string `json:"resolves,omitempty"`
}

// ActiveQuotaRetry returns a run's outstanding retry while its deadline is
// still in the future. A due retry is eligible for recheck.
func (idx *JournalIndex) ActiveQuotaRetry(project, slug string, now time.Time) (QuotaRetry, bool) {
	r := idx.QuotaRetries[project+"/"+slug]
	if !r.NotBefore.After(now) {
		return QuotaRetry{}, false
	}
	return r, true
}

// Fingerprint identifies a projected event's scheduling evidence, independent
// of which older obligations it replaced. Projected times have passed JSON
// decoding, so they are representable by the encoder too.
func (r QuotaRetry) Fingerprint() string {
	r.Resolves = nil
	b, _ := json.Marshal(r)
	return fmt.Sprintf("%x", sha256.Sum256(b))
}
