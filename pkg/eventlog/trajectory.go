package eventlog

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"
)

const MaxTrajectoryBytes = 8 << 20
const MaxTrajectoryEvents = 100
const maxSafeInteger = 9007199254740991

var (
	ErrTrajectoryInvalid  = errors.New("invalid trajectory")
	ErrTrajectoryConflict = errors.New("trajectory conflict")
	ErrTrajectoryGap      = errors.New("trajectory sequence gap")
	ErrTrajectoryNotFound = errors.New("trajectory not found")
	ErrTrajectoryTooLarge = errors.New("trajectory payload too large")
	ErrTrajectoryDenied   = errors.New("trajectory access denied")
	projectPattern        = regexp.MustCompile("^[A-Za-z0-9._-]{1,256}$")
	tracePattern          = regexp.MustCompile("^trj_[a-f0-9]{64}$")
)

type TrajectoryMetadata struct {
	Project               string `json:"project"`
	TraceID               string `json:"traceId"`
	SourceInstanceID      string `json:"sourceInstanceId"`
	SourceSessionID       string `json:"sourceSessionId"`
	RootSourceSessionID   string `json:"rootSourceSessionId"`
	ParentSourceSessionID string `json:"parentSourceSessionId,omitempty"`
	SourceFormatVersion   int32  `json:"sourceFormatVersion"`
	SchemaVersion         int32  `json:"schemaVersion"`
	HeaderJSON            string `json:"headerJson"`
	InheritedEventCount   int64  `json:"inheritedEventCount,string"`
	LoomSessionID         string `json:"loomSessionId,omitempty"`
	RootTraceID           string `json:"rootTraceId"`
	NextSeq               int64  `json:"nextSeq,string"`
	CreatedAt             string `json:"createdAt"`
	UpdatedAt             string `json:"updatedAt"`
}
type TrajectoryEvent struct {
	SourceSeq    int64  `json:"sourceSeq,string"`
	EventType    string `json:"eventType"`
	OccurredAtMS int64  `json:"occurredAtMs,string"`
	EventJSON    string `json:"eventJson"`
	ContentHash  string `json:"contentHash"`
	RecordedAt   string `json:"recordedAt"`
	EventID      string `json:"eventId"`
}
type TrajectoryPage struct {
	Metadata              TrajectoryMetadata `json:"metadata"`
	Events                []TrajectoryEvent  `json:"events"`
	NextCursor            string             `json:"nextCursor"`
	HasMore               bool               `json:"hasMore"`
	SnapshotHighWatermark int64              `json:"snapshotHighWatermark,string"`
	Coverage              string             `json:"coverage"`
}
type TrajectoryList struct {
	Trajectories []TrajectoryMetadata `json:"trajectories"`
	NextCursor   string               `json:"nextCursor"`
	HasMore      bool                 `json:"hasMore"`
}
type TrajectoryStore interface {
	Record(context.Context, string, string, string, string, any) error
	Get(context.Context, string, string, string) (TrajectoryMetadata, error)
	List(context.Context, string, string, string, string, int) (TrajectoryList, error)
	ReadPage(context.Context, string, string, string, string, int) (TrajectoryPage, error)
}

func digest(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func TraceID(owner, project, instance, session string) string {
	// Disable HTML escaping and retain literal Unicode, matching the compact JSON array contract.
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode([]string{owner, project, instance, session})
	return "trj_" + digest(strings.TrimSuffix(b.String(), "\n"))
}
func ValidTrajectoryProject(p string) bool { return projectPattern.MatchString(p) }
func ValidTraceID(id string) bool          { return tracePattern.MatchString(id) }
func validID(s string) bool {
	return len(s) > 0 && len(s) <= 1024 && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}
func TrajectoryLimit(n int) int {
	if n <= 0 {
		return 50
	}
	if n > MaxTrajectoryEvents {
		return MaxTrajectoryEvents
	}
	return n
}
func EncodeTrajectoryCursor(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}
func DecodeTrajectoryCursor(s string, v any) error {
	if len(s) > 4096 {
		return ErrTrajectoryInvalid
	}
	b, e := base64.RawURLEncoding.DecodeString(s)
	if e != nil || json.Unmarshal(b, v) != nil {
		return ErrTrajectoryInvalid
	}
	return nil
}
