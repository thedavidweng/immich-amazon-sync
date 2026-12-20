package syncer

import (
	"encoding/json"
	"errors"
	"time"
)

// statusApplyCore maps the single-row invariant read onto the reported
// status, with the same parse-failure contract as the row-by-row reads it
// replaces: malformed persisted timestamps are storage corruption.
func statusApplyCore(st *Status, row statusCoreRow) error {
	st.Paused = row.PauseReason != ""
	st.PauseReason = row.PauseReason
	if row.LastSuccess.Valid {
		t, err := time.Parse(time.RFC3339Nano, row.LastSuccess.String)
		if err != nil {
			return errors.New("storage_unavailable")
		}
		st.LastSuccess = &t
	}
	if row.AccountCode != "" {
		st.Errors[row.AccountCode]++
	}
	st.Workflow = row.Workflow
	st.WorkflowCode = row.WorkflowCode
	st.IncrementalScanning = row.Incremental
	if row.Watermark != "" {
		t, err := time.Parse(time.RFC3339Nano, row.Watermark)
		if err != nil {
			return errors.New("storage_unavailable")
		}
		st.LastIncremental = &t
	}
	return nil
}

// statusUsageFromCore rebuilds the observed-usage view from the core row,
// mirroring the persisted-usage mapping exactly.
func statusUsageFromCore(row statusCoreRow, threshold int64, holdEnabled bool) (UsageStatus, error) {
	status := UsageStatus{
		State: usageUnavailable, Capacity: usageUnknown, Entitlement: usageUnknown,
		VideoThresholdBytes: threshold,
	}
	observed := row.ObservedAt == "" && row.Calculated == "" && row.Categories == "" && row.UsageCode == "" && !row.UsageHold
	if observed {
		return status, nil
	}
	status.QuotaHold = row.UsageHold
	status.ErrorCode = row.UsageCode
	if row.Categories != "" {
		if err := json.Unmarshal([]byte(row.Categories), &status.Categories); err != nil {
			return status, errors.New("storage_unavailable")
		}
	}
	if row.ObservedAt != "" {
		t, err := time.Parse(time.RFC3339Nano, row.ObservedAt)
		if err != nil {
			return status, errors.New("storage_unavailable")
		}
		status.ObservedAt = &t
	}
	status.State = usageUnavailable
	if status.ObservedAt != nil && len(status.Categories) > 0 {
		status.State = usageStale
		if row.Calculated != "" && status.ErrorCode == "" {
			t, err := time.Parse(time.RFC3339Nano, row.Calculated)
			if err != nil {
				return status, errors.New("storage_unavailable")
			}
			status.LastCalculated = &t
			status.State = usageObserved
		}
	}
	status.describeThreshold(holdEnabled)
	return status, nil
}

// statusApplyAssets maps one consolidated grouped scan onto the lifecycle
// counts, the finite error codes and the exclusion breakdown.
func statusApplyAssets(st *Status, rows []statusAssetRow) {
	for _, row := range rows {
		if row.Exclusion != "" {
			st.Exclusions[row.Exclusion] += row.Count
			continue
		}
		switch row.State {
		case "pending":
			st.Pending += row.Count
		case "staged":
			st.Staged += row.Count
		case "running":
			st.Running += row.Count
		case "unconfirmed":
			st.Unconfirmed += row.Count
		case "confirmed":
			st.Confirmed += row.Count
		case "failed":
			st.Failed += row.Count
		case "blocked":
			st.Blocked += row.Count
		case "skipped":
			st.Skipped += row.Count
		case "deferred":
			st.Deferred += row.Count
		case "existing":
			st.Existing += row.Count
		case "delete_pending":
			st.DeletePending += row.Count
		case "deleted":
			st.Deleted += row.Count
		}
		if row.Code != "" && row.State != "skipped" {
			st.Errors[row.Code] += row.Count
		}
	}
}

// statusCounts indexes the combined scalar-count read. Disabled optional
// features occupy no slot, so the mapping follows the same conditionals as
// the query builder.
type statusCounts struct {
	Scanning                                       int
	EventsPending, EventsFailed                    int
	PairsComplete, PairsIncomplete                 int
	AlbumsPending, AlbumsUnconfirmed, AlbumsFailed int
	AssocPending, AssocUnconfirmed, AssocFailed    int
	AlbumsActive, AlbumsInaccessible               int
	EligibleRules                                  int
}

func statusMapCounts(values []int, pairs, mirrors bool) statusCounts {
	counts := statusCounts{}
	at := 0
	next := func() int {
		value := values[at]
		at++
		return value
	}
	counts.Scanning = next()
	counts.EventsPending = next()
	counts.EventsFailed = next()
	if pairs {
		counts.PairsComplete = next()
		counts.PairsIncomplete = next()
	}
	if mirrors {
		counts.AlbumsPending = next()
		counts.AlbumsUnconfirmed = next()
		counts.AlbumsFailed = next()
		counts.AssocPending = next()
		counts.AssocUnconfirmed = next()
		counts.AssocFailed = next()
		counts.AlbumsActive = next()
		counts.AlbumsInaccessible = next()
	}
	counts.EligibleRules = next()
	return counts
}
