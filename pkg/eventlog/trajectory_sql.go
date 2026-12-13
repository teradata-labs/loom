package eventlog

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// SQLTrajectoryStore uses shared SQL semantics; Postgres additionally sets the
// RLS principal for every transaction. It never touches recovery log tables.
// Both drivers accept the explicit $N bind parameters below; SQL is never rewritten.
type SQLTrajectoryStore struct {
	db       *sql.DB
	postgres bool
}

func NewSQLTrajectoryStore(db *sql.DB, postgres bool) *SQLTrajectoryStore {
	return &SQLTrajectoryStore{db: db, postgres: postgres}
}
func (s *SQLTrajectoryStore) tx(ctx context.Context, owner string, f func(*sql.Tx) error) error {
	if owner == "" {
		return ErrTrajectoryDenied
	}
	t, e := s.db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer func() { _ = t.Rollback() }()
	if s.postgres {
		if _, e = t.ExecContext(ctx, "SELECT pg_catalog.set_config('app.current_user_id', $1, true)", owner); e != nil {
			return e
		}
	}
	if e = f(t); e != nil {
		return e
	}
	return t.Commit()
}

const metaCols = "project,trace_id,source_instance_id,source_session_id,root_source_session_id,parent_source_session_id,source_format_version,schema_version,header_json,inherited_event_count,loom_session_id,root_trace_id,next_seq,created_at,updated_at"

type scanner interface{ Scan(...any) error }

func scanMeta(r scanner) (m TrajectoryMetadata, e error) {
	e = r.Scan(&m.Project, &m.TraceID, &m.SourceInstanceID, &m.SourceSessionID, &m.RootSourceSessionID, &m.ParentSourceSessionID, &m.SourceFormatVersion, &m.SchemaVersion, &m.HeaderJSON, &m.InheritedEventCount, &m.LoomSessionID, &m.RootTraceID, &m.NextSeq, &m.CreatedAt, &m.UpdatedAt)
	if errors.Is(e, sql.ErrNoRows) {
		e = ErrTrajectoryNotFound
	}
	return
}
func (s *SQLTrajectoryStore) get(ctx context.Context, t *sql.Tx, owner, p, id string, lock bool) (TrajectoryMetadata, error) {
	q := "SELECT " + metaCols + " FROM trajectory_streams WHERE owner_id=$1 AND project=$2 AND trace_id=$3"
	if lock && s.postgres {
		q += " FOR UPDATE"
	}
	return scanMeta(t.QueryRowContext(ctx, q, owner, p, id))
}

// Record assigns sequence numbers inside the same transaction as the insert.
// The caller never supplies trace IDs, owner ancestry or sequence numbers.
func (s *SQLTrajectoryStore) Record(ctx context.Context, owner, project, session, kind string, data any) error {
	return s.RecordEvent(ctx, owner, project, session, uuid.NewString(), kind, time.Now().UTC(), data)
}

// RecordEvent accepts a stable producer key so an ambiguous commit can be
// retried idempotently. Reusing the key for different content is a conflict.
func (s *SQLTrajectoryStore) RecordEvent(ctx context.Context, owner, project, session, key, kind string, occurred time.Time, data any) error {
	if !ValidTrajectoryProject(project) || !validID(session) || !validID(kind) || !validID(key) || occurred.UnixMilli() < 0 || occurred.UnixMilli() > maxSafeInteger {
		return ErrTrajectoryInvalid
	}
	payload, marshalErr := json.Marshal(data)
	if marshalErr != nil || len(payload) > MaxTrajectoryBytes-1024 {
		kind, payload = "capture/omitted", omissionPayload(kind, data, marshalErr, len(payload))
	}
	return s.tx(ctx, owner, func(t *sql.Tx) error {
		// Acquire the writer lock before reading on SQLite; serialize concurrent
		// native events for an owner's project on PostgreSQL.
		if s.postgres {
			if _, e := t.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtext($1),hashtext($2))", owner, project); e != nil {
				return e
			}
		} else {
			if _, e := t.ExecContext(ctx, "UPDATE trajectory_streams SET next_seq=next_seq WHERE 1=0"); e != nil {
				return e
			}
		}
		now := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
		instance, e := s.runtimeInstance(ctx, t)
		if e != nil {
			return e
		}
		m, e := s.ensureNativeStream(ctx, t, owner, project, instance, session, now, map[string]bool{})
		if e != nil {
			return e
		}
		var prevSeq int64
		var prevRaw string
		e = t.QueryRowContext(ctx, "SELECT source_seq,event_json FROM trajectory_events WHERE owner_id=$1 AND project=$2 AND trace_id=$3 AND record_key=$4", owner, project, m.TraceID, key).Scan(&prevSeq, &prevRaw)
		duplicate := e == nil
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		seq := m.NextSeq
		if duplicate {
			seq = prevSeq
		}
		if seq >= maxSafeInteger {
			return ErrTrajectoryTooLarge
		}
		raw, e := json.Marshal(struct {
			Type string          `json:"type"`
			Seq  int64           `json:"seq"`
			Time int64           `json:"time"`
			Data json.RawMessage `json:"data"`
		}{kind, seq, occurred.UnixMilli(), payload})
		if e != nil {
			return e
		}
		if duplicate {
			if string(raw) != prevRaw {
				return ErrTrajectoryConflict
			}
			return nil
		}
		_, e = t.ExecContext(ctx, "INSERT INTO trajectory_events(owner_id,project,trace_id,source_seq,record_key,event_type,occurred_at_ms,event_json,content_hash,recorded_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)", owner, project, m.TraceID, m.NextSeq, key, kind, occurred.UnixMilli(), string(raw), digest(string(raw)), now)
		if e != nil {
			return e
		}
		_, e = t.ExecContext(ctx, "UPDATE trajectory_streams SET next_seq=$1,updated_at=$2 WHERE owner_id=$3 AND project=$4 AND trace_id=$5", m.NextSeq+1, now, owner, project, m.TraceID)
		return e
	})
}

// A database-scoped runtime UUID survives process restarts and is shared by
// replicas writing to the same archive. It contains no tenant data.
func (s *SQLTrajectoryStore) runtimeInstance(ctx context.Context, t *sql.Tx) (string, error) {
	var id string
	e := t.QueryRowContext(ctx, "SELECT instance_id FROM trajectory_runtime WHERE singleton=1").Scan(&id)
	if e == nil {
		return id, nil
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return "", e
	}
	if _, e = t.ExecContext(ctx, "INSERT INTO trajectory_runtime(singleton,instance_id) VALUES(1,$1) ON CONFLICT(singleton) DO NOTHING", uuid.NewString()); e != nil {
		return "", e
	}
	e = t.QueryRowContext(ctx, "SELECT instance_id FROM trajectory_runtime WHERE singleton=1").Scan(&id)
	return id, e
}

func omissionPayload(kind string, data any, err error, size int) json.RawMessage {
	d := map[string]any{"originalType": kind, "payloadBytes": size, "reason": "payload exceeds capture limit"}
	if err != nil {
		d["reason"] = "payload cannot be serialized"
	}
	if fields, ok := data.(map[string]any); ok {
		for _, key := range []string{"turnId", "callId", "attemptId", "name"} {
			if value, ok := fields[key].(string); ok && len(value) <= 1024 {
				d[key] = value
			}
		}
	}
	raw, _ := json.Marshal(d)
	return raw
}

// Derive lineage from the persisted owner-scoped Loom session, not from a
// caller-supplied header. Create empty ancestor streams when needed.
func (s *SQLTrajectoryStore) ensureNativeStream(ctx context.Context, t *sql.Tx, owner, project, instance, session, now string, seen map[string]bool) (TrajectoryMetadata, error) {
	var m TrajectoryMetadata
	if seen[session] || len(seen) >= 128 {
		return m, ErrTrajectoryConflict
	}
	seen[session] = true
	var parent, epoch string
	q := "SELECT COALESCE(parent_session_id,''),COALESCE(CAST(NULLIF(incarnation,0) AS TEXT),CAST(created_at AS TEXT)) FROM sessions WHERE id=$1 AND user_id=$2"
	if s.postgres {
		q = "SELECT COALESCE(parent_session_id,''),CAST(EXTRACT(EPOCH FROM created_at) AS TEXT) FROM sessions WHERE id=$1 AND user_id=$2 AND deleted_at IS NULL"
	}
	e := t.QueryRowContext(ctx, q, session, owner).Scan(&parent, &epoch)
	if errors.Is(e, sql.ErrNoRows) {
		return m, ErrTrajectoryDenied
	}
	if e != nil {
		return m, e
	}
	source := digest(session + "\x00" + epoch)
	id := TraceID(owner, project, instance, source)
	current, e := s.get(ctx, t, owner, project, id, true)
	if e == nil {
		// A changed parent must not silently rewrite a retained graph. A cleared
		// parent (for example after deletion) retains its previously recorded lineage.
		if parent != "" {
			p, err := s.ensureNativeStream(ctx, t, owner, project, instance, parent, now, seen)
			if err != nil {
				return m, err
			}
			if current.ParentSourceSessionID != p.SourceSessionID || current.RootTraceID != p.RootTraceID {
				return m, ErrTrajectoryConflict
			}
		}
		return current, nil
	}
	if !errors.Is(e, ErrTrajectoryNotFound) {
		return m, e
	}
	m = TrajectoryMetadata{Project: project, TraceID: id, SourceInstanceID: instance, SourceSessionID: source, RootSourceSessionID: source, RootTraceID: id, SourceFormatVersion: 1, SchemaVersion: 1, LoomSessionID: session}
	if parent != "" {
		p, e := s.ensureNativeStream(ctx, t, owner, project, instance, parent, now, seen)
		if e != nil {
			return m, e
		}
		m.ParentSourceSessionID = p.SourceSessionID
		m.RootSourceSessionID = p.RootSourceSessionID
		m.RootTraceID = p.RootTraceID
	}
	header, _ := json.Marshal(map[string]any{"id": source, "version": 1, "sessionId": session, "origin": "loom"})
	m.HeaderJSON = string(header)
	_, e = t.ExecContext(ctx, "INSERT INTO trajectory_streams(owner_id,"+metaCols+") VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16)", owner, m.Project, m.TraceID, m.SourceInstanceID, m.SourceSessionID, m.RootSourceSessionID, m.ParentSourceSessionID, m.SourceFormatVersion, m.SchemaVersion, m.HeaderJSON, 0, m.LoomSessionID, m.RootTraceID, 0, now, now)
	return m, e
}

func (s *SQLTrajectoryStore) Get(ctx context.Context, owner, p, id string) (m TrajectoryMetadata, err error) {
	if !ValidTrajectoryProject(p) || !ValidTraceID(id) {
		return m, ErrTrajectoryInvalid
	}
	err = s.tx(ctx, owner, func(t *sql.Tx) error { var e error; m, e = s.get(ctx, t, owner, p, id, false); return e })
	return
}
func (s *SQLTrajectoryStore) ReadPage(ctx context.Context, owner, p, id, cursor string, limit int) (out TrajectoryPage, err error) {
	if !ValidTrajectoryProject(p) || !ValidTraceID(id) {
		return out, ErrTrajectoryInvalid
	}
	last := int64(-1)
	if cursor != "" {
		var v []json.RawMessage
		if DecodeTrajectoryCursor(cursor, &v) != nil || len(v) != 4 {
			return out, ErrTrajectoryInvalid
		}
		var version int
		var cp, ci string
		if json.Unmarshal(v[0], &version) != nil || json.Unmarshal(v[1], &cp) != nil || json.Unmarshal(v[2], &ci) != nil || json.Unmarshal(v[3], &last) != nil || version != 1 || cp != p || ci != id || last < -1 {
			return out, ErrTrajectoryInvalid
		}
	}
	err = s.tx(ctx, owner, func(t *sql.Tx) error {
		m, e := s.get(ctx, t, owner, p, id, false)
		if e != nil {
			return e
		}
		out.Metadata = m
		out.Coverage = "contiguous"
		out.SnapshotHighWatermark = m.NextSeq - 1
		if last > out.SnapshotHighWatermark {
			return ErrTrajectoryInvalid
		}
		out.Events = []TrajectoryEvent{}
		size := 0
		rows, e := t.QueryContext(ctx, "SELECT source_seq,event_type,occurred_at_ms,event_json,content_hash,recorded_at FROM trajectory_events WHERE owner_id=$1 AND project=$2 AND trace_id=$3 AND source_seq>$4 AND source_seq<=$5 ORDER BY source_seq LIMIT $6", owner, p, id, last, out.SnapshotHighWatermark, TrajectoryLimit(limit))
		if e != nil {
			return e
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var ev TrajectoryEvent
			if e = rows.Scan(&ev.SourceSeq, &ev.EventType, &ev.OccurredAtMS, &ev.EventJSON, &ev.ContentHash, &ev.RecordedAt); e != nil {
				return e
			}
			if size+len(ev.EventJSON) > MaxTrajectoryBytes && len(out.Events) > 0 {
				break
			}
			if ev.SourceSeq != last+1 {
				return ErrTrajectoryGap
			}
			size += len(ev.EventJSON)
			last = ev.SourceSeq
			ev.EventID = fmt.Sprintf("%s:%d", id, last)
			out.Events = append(out.Events, ev)
		}
		if e = rows.Err(); e != nil {
			return e
		}
		out.HasMore = last < out.SnapshotHighWatermark
		if len(out.Events) == 0 && out.HasMore {
			return ErrTrajectoryGap
		}
		out.NextCursor = EncodeTrajectoryCursor([]any{1, p, id, last})
		return nil
	})
	return
}
func (s *SQLTrajectoryStore) List(ctx context.Context, owner, p, root, cursor string, limit int) (out TrajectoryList, err error) {
	if !ValidTrajectoryProject(p) || (root != "" && !ValidTraceID(root)) {
		return out, ErrTrajectoryInvalid
	}
	at, id := "", ""
	if cursor != "" {
		var v []json.RawMessage
		var version int
		var cp, cr string
		if DecodeTrajectoryCursor(cursor, &v) != nil || len(v) != 5 || json.Unmarshal(v[0], &version) != nil || json.Unmarshal(v[1], &cp) != nil || json.Unmarshal(v[2], &cr) != nil || json.Unmarshal(v[3], &at) != nil || json.Unmarshal(v[4], &id) != nil || version != 1 || cp != p || cr != root || !ValidTraceID(id) {
			return out, ErrTrajectoryInvalid
		}
	}
	err = s.tx(ctx, owner, func(t *sql.Tx) error {
		// Keep the two indexed query shapes. SQLite treats $N as a named
		// parameter in encounter order, so bind the cursor timestamp twice.
		const prefix = "SELECT " + metaCols + " FROM trajectory_streams WHERE owner_id=$1 AND project=$2"
		const roots = prefix + " AND trace_id=root_trace_id AND (created_at>$3 OR (created_at=$4 AND trace_id>$5)) ORDER BY created_at,trace_id LIMIT $6"
		const children = prefix + " AND root_trace_id=$3 AND (created_at>$4 OR (created_at=$5 AND trace_id>$6)) ORDER BY created_at,trace_id LIMIT $7"
		n := TrajectoryLimit(limit)
		q := roots
		args := []any{owner, p}
		if root != "" {
			q = children
			args = append(args, root)
		}
		args = append(args, at, at, id, n+1)
		rows, e := t.QueryContext(ctx, q, args...)
		if e != nil {
			return e
		}
		defer func() { _ = rows.Close() }()
		out.Trajectories = []TrajectoryMetadata{}
		for rows.Next() {
			m, e := scanMeta(rows)
			if e != nil {
				return e
			}
			if len(out.Trajectories) == n {
				out.HasMore = true
				break
			}
			out.Trajectories = append(out.Trajectories, m)
			at, id = m.CreatedAt, m.TraceID
		}
		if e = rows.Err(); e != nil {
			return e
		}
		if id != "" {
			out.NextCursor = EncodeTrajectoryCursor([]any{1, p, root, at, id})
		}
		return nil
	})
	return
}

var _ TrajectoryStore = (*SQLTrajectoryStore)(nil)
