package fileversion

// The control project of a session store and a thread. One pair has
// exactly one control project, and the check runs under the registry lock.

import (
	"context"
	"fmt"
)

// RegisterControlProject registers the one control project of a session
// store and thread.
//
// A session store and a thread have exactly one control project: a second
// project for the same pair is refused, and a project that already controls
// another pair is refused too.
func (r *RootRegistry) RegisterControlProject(ctx context.Context, storeNamespace, threadID, project string) error {
	if storeNamespace == "" || threadID == "" || project == "" {
		return fmt.Errorf("fileversion: the control project has no identity: %w", ErrInvalid)
	}
	release, err := r.lock(ctx)
	if err != nil {
		return err
	}
	defer release()
	r.mu.Lock()
	defer r.mu.Unlock()
	file, err := r.read()
	if err != nil {
		return err
	}
	for _, existing := range file.Projects {
		sameThread := existing.StoreNamespace == storeNamespace && existing.ThreadID == threadID
		if sameThread {
			if existing.Project != project {
				return fmt.Errorf("fileversion: the session store %q and the thread %q already have the control project %q: %w",
					storeNamespace, threadID, existing.Project, ErrControlProjectConflict)
			}
			return nil
		}
		if existing.Project == project {
			return fmt.Errorf("fileversion: the project %q already controls another session store and thread: %w",
				project, ErrControlProjectConflict)
		}
	}
	file.Projects = append(file.Projects, ControlProject{
		StoreNamespace: storeNamespace, ThreadID: threadID, Project: project,
	})
	return r.write(file)
}

// CheckControlProject returns the control project of a session store and a
// thread.
func (r *RootRegistry) CheckControlProject(storeNamespace, threadID string) (string, bool) {
	file, err := r.read()
	if err != nil {
		return "", false
	}
	for _, existing := range file.Projects {
		if existing.StoreNamespace == storeNamespace && existing.ThreadID == threadID {
			return existing.Project, true
		}
	}
	return "", false
}
