package sessiond

import (
	"os"
	"sync/atomic"
)

// ActivityClassification is the daemon-owned safety classification for a pane.
type ActivityClassification string

const (
	ActivityIdle    ActivityClassification = "idle"
	ActivityBusy    ActivityClassification = "busy"
	ActivityUnknown ActivityClassification = "unknown"
)

// ActivityReason is the stable, user-safe reason behind a busy or unknown
// classification. These values are part of the close-warning contract.
type ActivityReason string

const (
	ActivityReasonCommandActive           ActivityReason = "command-active"
	ActivityReasonForegroundProcess       ActivityReason = "foreground-process"
	ActivityReasonCustomCommand           ActivityReason = "custom-command"
	ActivityReasonUnsupportedShell        ActivityReason = "unsupported-shell"
	ActivityReasonUnsupportedPlatform     ActivityReason = "unsupported-platform"
	ActivityReasonMissingLifecycle        ActivityReason = "missing-lifecycle"
	ActivityReasonStaleLifecycle          ActivityReason = "stale-lifecycle"
	ActivityReasonProcessInspectionFailed ActivityReason = "process-inspection-failed"
	ActivityReasonPTYInspectionFailed     ActivityReason = "pty-inspection-failed"
	ActivityReasonConflictingEvidence     ActivityReason = "conflicting-evidence"
)

// ActivityAssessment is a frozen classification for one root-process
// generation. Generation lets a future close transaction bind its decision to
// the exact process whose activity was inspected.
type ActivityAssessment struct {
	Classification ActivityClassification
	Reason         ActivityReason
	Generation     uint64
}

var nextProcessGeneration atomic.Uint64

type activitySnapshot struct {
	pid        int
	generation uint64
	exited     bool
	ptmx       *os.File
	revision   uint64
}

func (p *Pane) bindRootProcess(pid int) uint64 {
	p.activityMu.Lock()
	defer p.activityMu.Unlock()
	p.rootPID = pid
	p.rootGeneration = nextProcessGeneration.Add(1)
	p.rootExited = false
	p.activityRevision++
	return p.rootGeneration
}
func (p *Pane) markRootExited(generation uint64) {
	p.activityMu.Lock()
	defer p.activityMu.Unlock()
	if p.rootGeneration == generation {
		p.rootExited = true
		p.activityRevision++
	}
}
func (p *Pane) activitySnapshot() activitySnapshot {
	p.activityMu.Lock()
	defer p.activityMu.Unlock()
	return activitySnapshot{pid: p.rootPID, generation: p.rootGeneration, exited: p.rootExited, ptmx: p.ptmx, revision: p.activityRevision}
}
func (p *Pane) ProcessGeneration() uint64 { return p.activitySnapshot().generation }

// Without modifying shell startup files, a foreground shell is not proof of
// idleness. Unknown and busy panes both require explicit close confirmation.
func (p *Pane) ClassifyActivity() ActivityAssessment {
	snap := p.activitySnapshot()
	result := ActivityAssessment{Classification: ActivityUnknown, Reason: ActivityReasonMissingLifecycle, Generation: snap.generation}
	if snap.exited || snap.pid <= 0 || snap.ptmx == nil {
		return result
	}
	root, err := inspectProcessGroup(snap.pid)
	if err != nil {
		result.Reason = ActivityReasonProcessInspectionFailed
		return result
	}
	foreground, err := inspectForegroundPGRP(snap.ptmx)
	if err != nil {
		result.Reason = ActivityReasonPTYInspectionFailed
		return result
	}
	if foreground != root {
		result.Classification = ActivityBusy
		result.Reason = ActivityReasonForegroundProcess
	}
	return result
}
