package eventlog

import (
	"context"
	"encoding/json"
	"time"
)

// NativeRecorder is opt-in because prompt and tool data may contain secrets.
// One configured project receives records only for explicitly bound owners.
type NativeRecorder struct {
	store   TrajectoryStore
	project string
	owners  map[string]bool
}

func NewNativeRecorder(store TrajectoryStore, project, bindingsJSON string) (*NativeRecorder, error) {
	if store == nil || !ValidTrajectoryProject(project) {
		return nil, ErrTrajectoryInvalid
	}
	var bindings map[string][]string
	if json.Unmarshal([]byte(bindingsJSON), &bindings) != nil {
		return nil, ErrTrajectoryInvalid
	}
	r := &NativeRecorder{store: store, project: project, owners: map[string]bool{}}
	for owner, projects := range bindings {
		for _, p := range projects {
			if owner != "" && p == project {
				r.owners[owner] = true
			}
		}
	}
	if len(r.owners) == 0 {
		return nil, ErrTrajectoryDenied
	}
	return r, nil
}

func (r *NativeRecorder) Enabled(owner string) bool { return r != nil && r.owners[owner] }

func (r *NativeRecorder) Record(ctx context.Context, owner, session, kind string, data any) error {
	if !r.Enabled(owner) {
		return nil
	}
	// Finish traces even if the turn was cancelled, but bound the time spent.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	return r.store.Record(ctx, owner, r.project, session, kind, data)
}
