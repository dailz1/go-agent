package host

// The managed resume.
//
// The resume recovers the files first and then continues the named durable
// thread. The kernel call and the round-start scan run beside each other:
// the resume reads the thread's own state while the scan reads the managed
// root.
//
// A thread that was settled and cancelled returns the read-only snapshot of
// the kernel. Such a resume saves nothing: it publishes no round-start
// result, it leaves no save point and it closes its duty with the no-run
// reason of a cancelled read-only resume.

import (
	"context"

	"github.com/dailz1/go-agent/agent"
)

// ResumeThread continues one durable thread.
//
// The thread must be named: the session never resumes a thread it does not
// know. The managed resume is the only entry point that continues a thread
// without a new input.
func (s *Session) ResumeThread(ctx context.Context, thread string) (*agent.RunResult, error) {
	if err := s.checkOpen(); err != nil {
		return nil, err
	}
	if err := requireExplicitThread(thread); err != nil {
		return nil, err
	}
	run := s.newRun(RunRequest{ThreadID: thread, HostRequestID: "resume:" + thread})
	if err := run.claim(); err != nil {
		return nil, err
	}
	ctx, cancel := run.deriveStreamContext(ctx)
	defer cancel()
	if err := run.begin(ctx); err != nil {
		run.finish(ctx, "failed")
		return nil, err
	}
	// A resumed duty continues the original run: its start record is the
	// one the admission resumed, and the redirect of the duty names it.
	if duty := run.obligationNow(); duty.Obligation != "" {
		if admission, _, err := s.workspace.AdmissionOf(ctx, duty.Obligation); err == nil {
			run.setResumedStart(admission.ResumedStartRef)
		}
	}
	result, err := run.agent.ResumeThread(ctx, thread)
	if err != nil {
		run.finish(ctx, "failed")
		return nil, err
	}
	if result.Cancelled {
		// The settled thread answers with a read-only snapshot: it never
		// entered the session, so nothing of it is saved.
		run.finish(ctx, "cancelledReadOnly")
		return result, nil
	}
	run.finish(ctx, "completed")
	return result, nil
}
