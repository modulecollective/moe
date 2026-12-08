package cli

import (
	"encoding/json"
	"fmt"
	"io"

	"github.com/modulecollective/moe/internal/git"
	"github.com/modulecollective/moe/internal/repolock"
	"github.com/modulecollective/moe/internal/run"
	"github.com/modulecollective/moe/internal/trailers"
)

// clockQuota belongs to one docket ride, bound/restored like consent.
// Dispatchers keep integer results; admission carries typed details here.
var clockQuota *docketQuota

// docketQuota journals a ride's quota deferral. While the deferred target
// matches the pending selection, the head holds the docket (quotaWaitHold).
type docketQuota struct {
	root string
	// A claimed CI repair cannot be continued by a later ride. Later quota
	// exhaustion yields, but must not issue a retry for that repair.
	repairClaimed bool
}

func quotaRetryTrailer(e run.QuotaRetry) (trailers.Block, error) {
	b, err := json.Marshal(e)
	return trailers.Block{QuotaRetry: string(b)}, err
}

// record commits the deferral as an empty journal commit on the run. A newer
// deferral for the same run replaces it; one whose time has passed holds
// nothing. --only keeps whatever the root index holds out of the commit:
// the deferral carries its trailer and nothing else.
func (q *docketQuota) record(d quotaDeferral, stderr io.Writer) error {
	t := d.target
	key := t.Project + "/" + t.Run
	if q.repairClaimed {
		moePrintf(stderr, "docket: CI repair %s stopped at %s for quota; claim remains spent — fresh operator input is required\n", key, t.Stage)
		return nil
	}
	e := run.QuotaRetry{Project: t.Project, Token: key, NotBefore: d.retryAt, Targets: []run.QuotaTarget{t}}
	block, err := quotaRetryTrailer(e)
	if err != nil {
		return err
	}
	block.Run, block.Project, block.Consent = t.Run, t.Project, walkConsent()
	when := d.retryAt.Local().Format("2006-01-02 15:04:05 MST")
	err = repolock.With(q.root, repolock.Options{Purpose: "quota-retry", Run: key}, func() error {
		return git.Run(q.root, "commit", "--allow-empty", "--only", "-m",
			fmt.Sprintf("Defer %s %s for quota until %s\n\n", key, t.Stage, when)+block.String())
	})
	if err == nil {
		moePrintf(stderr, "docket: %s deferred for quota at %s — holds the docket until %s while the head's pending stage, backend and model match\n", key, t.Stage, when)
	}
	return err
}

// Genuine failures dominate quota pacing; interruption stops the walk.
func combineRideExit(current, next int) int {
	if next == exitInterrupted {
		return next
	}
	// A yield to operator control is the operator's decision, not a
	// failed ride: no backoff.
	if next == exitYielded {
		return current
	}
	// A ride parked at a gate ran its stage and committed; nothing broke
	// for a backoff to pace.
	if next == exitParked {
		return current
	}
	if next != 0 && (current == 0 || current == exitQuotaDeferred) {
		return next
	}
	return current
}
