package ci

// Read-side helpers and pure note planning for main-CI surfaces (INFRA-136):
// the brief, get_ticket's derived ci section, and the server-generated ticket
// thread notes on canonical transitions. Everything here is read-only except
// TransitionNotes, which only plans text; lifecycle posts the notes through
// the same system message path as other server notes.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"shamrock.systems/projects/internal/events"
	"shamrock.systems/projects/internal/model"
)

// FailureState is the latest ci_failures row for a fingerprint: the open
// failure when there is one, else the latest cleared row. It carries
// ClearedAt so get_ticket can tell cleared failures from failures that were
// never seen.
type FailureState struct {
	Failure
	ClearedAt *time.Time
}

// LoadFailureStates returns the latest failure state per fingerprint for a
// project/branch (open rows win over cleared history; when only cleared rows
// exist the newest cleared_at wins). It never calls GitHub.
func LoadFailureStates(ctx context.Context, pool *pgxpool.Pool, projectID, branch string) (map[string]FailureState, error) {
	rows, err := pool.Query(ctx, `
		SELECT DISTINCT ON (fingerprint)
		       fingerprint, kind, name, conclusion, head_sha, first_bad_sha, details_url,
		       first_seen_at, confirmed_at, cleared_at
		FROM ci_failures
		WHERE project_id = $1 AND branch = $2
		ORDER BY fingerprint, (cleared_at IS NULL) DESC, COALESCE(cleared_at, updated_at) DESC, id DESC
	`, projectID, branch)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]FailureState{}
	for rows.Next() {
		var st FailureState
		if err := rows.Scan(&st.Fingerprint, &st.Kind, &st.Name, &st.Conclusion, &st.HeadSHA,
			&st.FirstBadSHA, &st.DetailsURL, &st.FirstSeenAt, &st.ConfirmedAt, &st.ClearedAt); err != nil {
			return nil, err
		}
		out[st.Fingerprint] = st
	}
	return out, rows.Err()
}

// TicketFingerprintStatus is one CI-Fingerprint line of a ci-main ticket,
// derived on read from ci_status/ci_failures and the coverage helper.
// Status is failing (active on the branch, not covered by an open/recent
// wontfix ticket), covered (active and covered by such a ticket), or cleared
// (no longer active). HeadSHA is the branch's current head; FailureHeadSHA is
// where the open failure was last seen.
type TicketFingerprintStatus struct {
	Fingerprint    string     `json:"fingerprint"`
	Kind           string     `json:"kind,omitempty"`
	Name           string     `json:"name,omitempty"`
	Status         string     `json:"status"`
	HeadSHA        string     `json:"head_sha"`
	FailureHeadSHA string     `json:"failure_head_sha,omitempty"`
	AgeMin         int        `json:"age_min"`
	FirstSeenAt    *time.Time `json:"first_seen_at,omitempty"`
	FirstBadSHA    string     `json:"first_bad_sha,omitempty"`
	Conclusion     string     `json:"conclusion,omitempty"`
	CoveredBy      string     `json:"covered_by,omitempty"`
	ClearedAt      *time.Time `json:"cleared_at,omitempty"`
}

// TicketCI is the read-only derived CI section get_ticket returns for a
// ticket labelled ci-main. The ticket body keeps the static evidence.
type TicketCI struct {
	Branch         string                    `json:"branch"`
	Repo           string                    `json:"repo,omitempty"`
	State          string                    `json:"state"`
	Why            string                    `json:"why"`
	HeadSHA        string                    `json:"head_sha"`
	RedSince       *time.Time                `json:"red_since"`
	LastGreenSHA   string                    `json:"last_green_sha"`
	StuckSince     *time.Time                `json:"stuck_since"`
	UnknownReason  string                    `json:"unknown_reason"`
	UpdatedAt      *time.Time                `json:"updated_at"`
	Fingerprints   []TicketFingerprintStatus `json:"fingerprints"`
	UncoveredCount int                       `json:"uncovered_count,omitempty"`
}

// BuildTicketCI derives a ticket's live CI section from the branch snapshot,
// the ticket's parsed fingerprints, the coverage map and failure history.
// snapshotOK false means no ci_status row exists yet: unknown with the
// no-backfill reason. now is the clock for ages.
func BuildTicketCI(branch string, snap Snapshot, snapshotOK bool, fps []model.CIFingerprint,
	coverage map[string]model.FingerprintCoverage, history map[string]FailureState, now time.Time) TicketCI {
	out := TicketCI{Branch: branch, Fingerprints: []TicketFingerprintStatus{}}
	active := map[string]bool{}
	if !snapshotOK {
		out.State = StateUnknown
		out.UnknownReason = UnknownNoPush(branch)
	} else {
		st := snap.Status
		out.Repo = st.Repo
		out.State = st.State
		out.Why = st.Why
		out.HeadSHA = st.HeadSHA
		out.RedSince = st.RedSince
		out.LastGreenSHA = st.LastGreenSHA
		out.StuckSince = st.StuckSince
		out.UnknownReason = st.UnknownReason
		if !st.UpdatedAt.IsZero() {
			t := st.UpdatedAt
			out.UpdatedAt = &t
		}
		for _, fp := range st.Fingerprints {
			active[fp] = true
		}
		// Provisional failures are live on the branch too, even though they
		// are not in the confirmed fingerprint set yet.
		for _, f := range snap.Failures {
			active[f.Fingerprint] = true
		}
	}
	open := map[string]Failure{}
	if snapshotOK {
		for _, f := range snap.Failures {
			open[f.Fingerprint] = f
		}
	}
	uncovered := 0
	for _, fp := range fps {
		entry := TicketFingerprintStatus{
			Fingerprint: fp.Raw,
			Kind:        fp.Kind,
			Name:        fp.Name,
			HeadSHA:     out.HeadSHA,
		}
		// The coverage map already applies the wontfix 7-day window.
		var cov *model.FingerprintCoverage
		if c, ok := coverage[fp.Raw]; ok {
			c := c
			cov = &c
			entry.CoveredBy = c.TicketKey
		}
		fail, hasFail := open[fp.Raw]
		hist, hasHist := history[fp.Raw]
		isActive := active[fp.Raw]
		if !hasFail && hasHist && hist.ClearedAt == nil {
			fail, hasFail = hist.Failure, true
			isActive = true
		}
		switch {
		case isActive:
			if hasFail {
				entry.FailureHeadSHA = fail.HeadSHA
				entry.FirstSeenAt = timePtr(fail.FirstSeenAt)
				entry.FirstBadSHA = fail.FirstBadSHA
				entry.Conclusion = fail.Conclusion
				entry.AgeMin = ageMinutes(now, fail.FirstSeenAt)
			} else if out.State == StateStuck && out.StuckSince != nil {
				entry.FirstSeenAt = out.StuckSince
				entry.AgeMin = ageMinutes(now, *out.StuckSince)
			} else if out.UpdatedAt != nil {
				entry.AgeMin = ageMinutes(now, *out.UpdatedAt)
			}
			if cov != nil && cov.Status != model.StatusDone {
				entry.Status = "covered"
			} else {
				entry.Status = "failing"
				uncovered++
			}
		default:
			entry.Status = "cleared"
			if hasHist && hist.ClearedAt != nil {
				entry.ClearedAt = hist.ClearedAt
				entry.FirstSeenAt = timePtr(hist.FirstSeenAt)
				entry.FailureHeadSHA = hist.HeadSHA
				entry.FirstBadSHA = hist.FirstBadSHA
				entry.Conclusion = hist.Conclusion
				entry.AgeMin = ageMinutes(now, *hist.ClearedAt)
			}
		}
		out.Fingerprints = append(out.Fingerprints, entry)
	}
	sort.SliceStable(out.Fingerprints, func(i, j int) bool {
		return out.Fingerprints[i].Fingerprint < out.Fingerprints[j].Fingerprint
	})
	out.UncoveredCount = uncovered
	return out
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func ageMinutes(now, since time.Time) int {
	if since.IsZero() || now.Before(since) {
		return 0
	}
	return int(now.Sub(since).Minutes())
}

// TicketFingerprints is one open ci-main ticket as note planning sees it.
type TicketFingerprints struct {
	ID           string
	Key          string
	Fingerprints []string
}

// TicketNote is one server-generated thread note for a ticket.
type TicketNote struct {
	TicketID  string
	TicketKey string
	Content   string
}

// TransitionNotes plans the minimal server-generated state notes for one
// canonical ci.main.changed event, one per relevant open ci-main ticket. It
// is pure: no check output enters; names come from parsed fingerprints and
// are sanitized, and only state tokens, branch, short head sha, counts and
// server-written why are used. A note is planned only when the event's
// canonical transition matches:
//   - new failure joining the set (to failing with Added fingerprints): on
//     tickets covering an added fingerprint;
//   - cleared/green-after-red (to green from non-green, or fingerprints
//     removed): on tickets whose fingerprints are now cleared, "main green at
//     <sha7>; please close";
//   - stuck: on tickets covering a stuck fingerprint;
//   - effects_failing: on tickets covering an added/current effect
//     fingerprint, noting a possible grants failure.
func TransitionNotes(d events.CIMainChangedData, tickets []TicketFingerprints) []TicketNote {
	if len(tickets) == 0 || (d.Branch == "" && d.To == "") {
		return nil
	}
	sha := shortSHA(d.HeadSHA)
	branch := sanitizeNoteText(d.Branch, 40)
	if branch == "" {
		branch = "main"
	}
	added := map[string]bool{}
	for _, fp := range d.Added {
		added[fp] = true
	}
	removed := map[string]bool{}
	for _, fp := range d.Removed {
		removed[fp] = true
	}
	current := map[string]bool{}
	for _, fp := range d.Fingerprints {
		current[fp] = true
	}
	nameOf := func(fp string) string {
		if parsed, err := model.ParseCIFingerprint(fp); err == nil {
			return sanitizeNoteText(parsed.Name, 120)
		}
		return sanitizeNoteText(fp, 120)
	}
	namesOf := func(fps []string) string {
		var b strings.Builder
		for i, fp := range fps {
			if i > 0 {
				b.WriteString(", ")
			}
			b.WriteString(nameOf(fp))
		}
		return sanitizeNoteText(b.String(), 300)
	}
	var out []TicketNote
	for _, t := range tickets {
		if t.ID == "" {
			continue
		}
		has := func(fp string) bool {
			for _, x := range t.Fingerprints {
				if x == fp {
					return true
				}
			}
			return false
		}
		coveredAny := func(set map[string]bool) bool {
			for _, fp := range t.Fingerprints {
				if set[fp] {
					return true
				}
			}
			return false
		}
		allCleared := len(t.Fingerprints) > 0
		for _, fp := range t.Fingerprints {
			if current[fp] && !removed[fp] {
				allCleared = false
				break
			}
		}
		var content string
		switch d.To {
		case StateGreen:
			if d.From != StateGreen && (allCleared || coveredAny(removed)) {
				content = fmt.Sprintf("%s green at %s; please close", branch, sha)
			}
		case StateStuck:
			var stuckFPs []string
			for fp := range added {
				if strings.Contains(fp, ":stuck:") {
					stuckFPs = append(stuckFPs, fp)
				}
			}
			if len(stuckFPs) == 0 {
				for fp := range current {
					if strings.Contains(fp, ":stuck:") {
						stuckFPs = append(stuckFPs, fp)
					}
				}
			}
			sort.Strings(stuckFPs)
			if len(stuckFPs) > 0 && coveredAny(sliceSet(stuckFPs)) {
				why := sanitizeNoteText(d.Why, 160)
				if why == "" {
					why = "stuck"
				}
				content = fmt.Sprintf("%s stuck at %s: %s", branch, sha, why)
			}
		case StateEffectsFailing:
			var effectFPs []string
			for fp := range added {
				if strings.Contains(fp, ":effect:") {
					effectFPs = append(effectFPs, fp)
				}
			}
			if len(effectFPs) == 0 {
				for fp := range current {
					if strings.Contains(fp, ":effect:") {
						effectFPs = append(effectFPs, fp)
					}
				}
			}
			sort.Strings(effectFPs)
			var relevant []string
			for _, fp := range effectFPs {
				if has(fp) {
					relevant = append(relevant, fp)
				}
			}
			if len(relevant) > 0 {
				content = fmt.Sprintf("%s effects failing at %s: %s (a possible grants approval failure looks the same; please check)", branch, sha, namesOf(relevant))
			}
		case StateFailing:
			var joined []string
			for fp := range added {
				if has(fp) {
					joined = append(joined, fp)
				}
			}
			sort.Strings(joined)
			if len(joined) > 0 {
				content = fmt.Sprintf("%s failing at %s: new failure joining the set: %s", branch, sha, namesOf(joined))
			} else {
				var cleared []string
				for fp := range removed {
					if has(fp) && !current[fp] {
						cleared = append(cleared, fp)
					}
				}
				sort.Strings(cleared)
				if len(cleared) > 0 && allCleared {
					content = fmt.Sprintf("%s at %s: %s cleared; please close", branch, sha, namesOf(cleared))
				}
			}
		}
		if content != "" {
			out = append(out, TicketNote{TicketID: t.ID, TicketKey: t.Key, Content: content})
		}
	}
	return out
}

func sliceSet(list []string) map[string]bool {
	m := make(map[string]bool, len(list))
	for _, s := range list {
		m[s] = true
	}
	return m
}

func shortSHA(sha string) string {
	sha = strings.TrimSpace(sha)
	if sha == "" {
		return "unknown"
	}
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

// sanitizeNoteText strips control characters/newlines, replaces backticks and
// clips to max runes so names or server text cannot break formatting or carry
// instructions into a thread.
func sanitizeNoteText(s string, max int) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' {
			b.WriteRune(' ')
			continue
		}
		if r < 0x20 || r == 0x7f {
			continue
		}
		if r == '`' {
			r = '\''
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	rs := []rune(out)
	if max > 0 && len(rs) > max {
		out = string(rs[:max]) + "…"
	}
	return out
}

// ChangeNotifier receives each canonical ci.main.changed event after its
// transaction committed, so server-generated thread notes are tied to the
// state-change event itself (and deduped with it).
type ChangeNotifier interface {
	CIChanged(ctx context.Context, projectID string, data events.CIMainChangedData) error
}

// DecodeChangedData extracts the typed ci.main.changed payload from an
// emitted event's Data (typed struct or raw JSON), for notifiers.
func DecodeChangedData(ev events.Event) (events.CIMainChangedData, bool) {
	switch d := ev.Data.(type) {
	case events.CIMainChangedData:
		return d, true
	case *events.CIMainChangedData:
		if d == nil {
			return events.CIMainChangedData{}, false
		}
		return *d, true
	case []byte:
		var out events.CIMainChangedData
		if len(d) == 0 || json.Unmarshal(d, &out) != nil {
			return events.CIMainChangedData{}, false
		}
		return out, true
	case json.RawMessage:
		var out events.CIMainChangedData
		if len(d) == 0 || json.Unmarshal(d, &out) != nil {
			return events.CIMainChangedData{}, false
		}
		return out, true
	}
	raw, err := json.Marshal(ev.Data)
	if err != nil {
		return events.CIMainChangedData{}, false
	}
	var out events.CIMainChangedData
	if err := json.Unmarshal(raw, &out); err != nil {
		return events.CIMainChangedData{}, false
	}
	return out, true
}
