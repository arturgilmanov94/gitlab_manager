package app

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// syncStamp is the outcome of the last background sync, shown in the header.
type syncStamp struct {
	At    time.Time
	Error string
	OK    time.Time // the last sync that went through without an error (zero = none since the start)
}

// AutoSyncState reports when the background sync last ran and its last error ("" = fine).
func (s *Service) AutoSyncState() (time.Time, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSync.At, s.lastSync.Error
}

// LastGoodSync is when the background sync last went through without an error (zero = not since the start).
func (s *Service) LastGoodSync() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastSync.OK
}

// stampSync records the outcome of a background sync. A new error and the recovery go to the server log, so a
// failure that is gone by the time someone looks can still be found.
func (s *Service) stampSync(msg string) {
	now := time.Now()
	s.mu.Lock()
	previous := s.lastSync.Error
	s.lastSync.At, s.lastSync.Error = now, msg
	if msg == "" {
		s.lastSync.OK = now
	}
	s.mu.Unlock()
	switch {
	case msg != "" && msg != previous:
		fmt.Printf("%s auto sync failed: %s\n", now.Format("2006-01-02 15:04:05"), msg)
	case msg == "" && previous != "":
		fmt.Printf("%s auto sync is fine again\n", now.Format("2006-01-02 15:04:05"))
	}
}

// RunAutoSync refreshes MRs and issues from GitLab every interval until ctx is done, so the lists stay current
// without pressing «Синхронизировать». The first pass runs right away. Open pages notice the change through
// DataVersion and refresh themselves.
func (s *Service) RunAutoSync(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s.autoSyncOnce()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) autoSyncOnce() {
	if host, _ := s.DefaultProject(); host == "" {
		return
	}
	// VPN off: do not wait for glab to time out on every MR; the header shows the state.
	if offline := s.CheckGitLab(); offline != "" {
		s.stampSync(OfflineHint + " (" + offline + ")")
		return
	}
	msg := ""
	if res, err := s.SyncMRs(); err != nil {
		msg = "MR: " + err.Error()
	} else if len(res.Problems) > 0 {
		msg = fmt.Sprintf("не все MR обновились (%d): %s", len(res.Problems), strings.Join(res.Problems[:min(3, len(res.Problems))], "; "))
	}
	if _, err := s.SyncIssues(); err != nil {
		if msg != "" {
			msg += "; "
		}
		msg += "задачи: " + err.Error()
	}
	s.stampSync(msg)
}

// DataVersion identifies the current state of what a page shows: from GitLab (MRs and issues as synced) and the
// runs. An open page reloads itself once it differs from the version the page was rendered with. mrID > 0 narrows
// it to one MR and its runs (the MR page), 0 covers everything (lists and the overview).
func (s *Service) DataVersion(mrID int64) string {
	return s.DB.DataFingerprint(mrID)
}
