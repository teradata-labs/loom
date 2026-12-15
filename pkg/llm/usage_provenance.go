package llm

import (
	"bytes"
	"encoding/json"

	llmtypes "github.com/teradata-labs/loom/pkg/llm/types"
)

// UsageCounter names one usage figure of a provider response.
type UsageCounter string

// The usage counters a provider client can report. Each maps to one
// types.Usage field and one llm.tokens.* span attribute.
const (
	UsageInput      UsageCounter = "input"
	UsageOutput     UsageCounter = "output"
	UsageTotal      UsageCounter = "total"
	UsageCacheRead  UsageCounter = "cache_read"
	UsageCacheWrite UsageCounter = "cache_write"
)

// UsageCounters lists every usage counter, in a fixed order.
var UsageCounters = []UsageCounter{UsageInput, UsageOutput, UsageTotal, UsageCacheRead, UsageCacheWrite} //nolint:gochecknoglobals // read-only list of the counter names

// UsageSource says how a provider client obtained one usage counter.
type UsageSource uint8

const (
	// UsageUndeclared is the zero value: the client says nothing about the
	// counter, either because its provider does not define it or because the
	// client predates usage provenance. InstrumentedProvider records such a
	// counter as it always has.
	UsageUndeclared UsageSource = iota
	// UsageReported means the provider's response contained the counter's
	// field. A field present with the value 0 is reported.
	UsageReported
	// UsageUnreported means the provider defines the counter but the response
	// did not contain it. The types.Usage field then holds 0, which means
	// "unknown", not "zero".
	UsageUnreported
	// UsageEstimated means the client computed the value itself (the stream
	// chunk-count fallback). The provider did not report it either.
	UsageEstimated
)

// Metadata key prefixes for usage provenance. Each key is the prefix plus a
// UsageCounter and holds the bool true. None of the keys contains "token", so
// span-attribute credential redaction, which treats keys containing "token"
// as possible credentials, keeps them.
const (
	// MetadataUsageReportedPrefix marks a counter the provider reported. It is
	// read by InstrumentedProvider and is not copied to the span: the counter
	// itself on the span says the same thing.
	MetadataUsageReportedPrefix = "llm.usage_reported."
	// MetadataUsageUnreportedPrefix marks a counter the provider defines but
	// did not report (also set for an estimated counter). Copied to the span.
	MetadataUsageUnreportedPrefix = "llm.usage_unreported."
	// MetadataUsageEstimatedPrefix marks a counter whose types.Usage value the
	// client computed itself. Copied to the span.
	MetadataUsageEstimatedPrefix = "llm.usage_estimated."
	// SpanUsageEstimatePrefix is the span attribute prefix under which
	// InstrumentedProvider records an estimated counter's value, so that it is
	// never recorded as an llm.tokens.* token count.
	SpanUsageEstimatePrefix = "llm.usage_estimate."
	// MetadataUsageValuePrefix marks the value the provider reported for a
	// counter whose types.Usage field holds another figure (the client kept
	// its earlier value there, for example the stream chunk count). It holds
	// an int, is set only together with the counter's reported flag, and is
	// read by InstrumentedProvider, which records it as the counter's token
	// count. It is not copied to the span.
	MetadataUsageValuePrefix = "llm.usage_value."
)

// UsageProvenance holds the UsageSource of each usage counter of one response.
// The zero value declares nothing.
type UsageProvenance struct {
	Input      UsageSource
	Output     UsageSource
	Total      UsageSource
	CacheRead  UsageSource
	CacheWrite UsageSource
}

// Source returns the source of one counter.
func (p UsageProvenance) Source(c UsageCounter) UsageSource {
	switch c {
	case UsageInput:
		return p.Input
	case UsageOutput:
		return p.Output
	case UsageTotal:
		return p.Total
	case UsageCacheRead:
		return p.CacheRead
	case UsageCacheWrite:
		return p.CacheWrite
	}
	return UsageUndeclared
}

// Set sets the source of one counter.
func (p *UsageProvenance) Set(c UsageCounter, s UsageSource) {
	switch c {
	case UsageInput:
		p.Input = s
	case UsageOutput:
		p.Output = s
	case UsageTotal:
		p.Total = s
	case UsageCacheRead:
		p.CacheRead = s
	case UsageCacheWrite:
		p.CacheWrite = s
	}
}

// Declared reports whether the client declared the source of any counter.
func (p UsageProvenance) Declared() bool {
	return p != UsageProvenance{}
}

// Missing reports whether any of the given counters is unreported or
// estimated. A cost computed from such a counter is not a known cost.
func (p UsageProvenance) Missing(counters ...UsageCounter) bool {
	for _, c := range counters {
		if s := p.Source(c); s == UsageUnreported || s == UsageEstimated {
			return true
		}
	}
	return false
}

// SumSource is the source of a figure the client computes as the sum of
// other counters:
//
//   - reported when every part was reported;
//   - unreported when no part was reported (the sum is 0 and means nothing);
//   - estimated otherwise: a part was estimated, or some parts were reported
//     and others were not. The sum is then a count the client computed, not
//     one the provider reported; it stays in types.Usage, and on the span it
//     goes under the estimate key, never as a token count.
//
// Undeclared parts make the sum undeclared.
func SumSource(parts ...UsageSource) UsageSource {
	reported, unreported, estimated := 0, 0, 0
	for _, s := range parts {
		switch s {
		case UsageUndeclared:
			return UsageUndeclared
		case UsageReported:
			reported++
		case UsageUnreported:
			unreported++
		case UsageEstimated:
			estimated++
		}
	}
	switch {
	case estimated > 0:
		return UsageEstimated
	case unreported == 0:
		return UsageReported
	case reported == 0:
		return UsageUnreported
	}
	return UsageEstimated
}

// PresenceSource maps "the response contained the field" to a UsageSource.
func PresenceSource(present bool) UsageSource {
	if present {
		return UsageReported
	}
	return UsageUnreported
}

// Apply writes the provenance into an LLMResponse metadata map, creating the
// map when needed, and returns it. Undeclared counters write nothing.
func (p UsageProvenance) Apply(md map[string]interface{}) map[string]interface{} {
	if !p.Declared() {
		return md
	}
	if md == nil {
		md = make(map[string]interface{}, len(UsageCounters))
	}
	for _, c := range UsageCounters {
		name := string(c)
		delete(md, MetadataUsageReportedPrefix+name)
		delete(md, MetadataUsageUnreportedPrefix+name)
		delete(md, MetadataUsageEstimatedPrefix+name)
		if p.Source(c) != UsageReported {
			// A reported value belongs to a reported counter only.
			delete(md, MetadataUsageValuePrefix+name)
		}
		switch p.Source(c) {
		case UsageReported:
			md[MetadataUsageReportedPrefix+name] = true
		case UsageUnreported:
			md[MetadataUsageUnreportedPrefix+name] = true
		case UsageEstimated:
			md[MetadataUsageUnreportedPrefix+name] = true
			md[MetadataUsageEstimatedPrefix+name] = true
		}
	}
	return md
}

// UsageProvenanceFrom reads the provenance a client wrote with Apply.
func UsageProvenanceFrom(md map[string]interface{}) UsageProvenance {
	var p UsageProvenance
	for _, c := range UsageCounters {
		name := string(c)
		switch {
		case metadataTrue(md, MetadataUsageEstimatedPrefix+name):
			p.Set(c, UsageEstimated)
		case metadataTrue(md, MetadataUsageUnreportedPrefix+name):
			p.Set(c, UsageUnreported)
		case metadataTrue(md, MetadataUsageReportedPrefix+name):
			p.Set(c, UsageReported)
		}
	}
	return p
}

func metadataTrue(md map[string]interface{}, key string) bool {
	v, _ := md[key].(bool)
	return v
}

// UsageValue returns the types.Usage field of one counter.
func UsageValue(u llmtypes.Usage, c UsageCounter) int {
	switch c {
	case UsageInput:
		return u.InputTokens
	case UsageOutput:
		return u.OutputTokens
	case UsageTotal:
		return u.TotalTokens
	case UsageCacheRead:
		return u.CacheReadInputTokens
	case UsageCacheWrite:
		return u.CacheCreationInputTokens
	}
	return 0
}

// ReportedUsageValue returns the value of a reported counter as the provider
// reported it: the MetadataUsageValuePrefix value when the client wrote one,
// else the types.Usage field. ok is false for a counter that is not reported.
func ReportedUsageValue(u llmtypes.Usage, md map[string]interface{}, c UsageCounter) (v int, ok bool) {
	if UsageProvenanceFrom(md).Source(c) != UsageReported {
		return 0, false
	}
	if rv, found := md[MetadataUsageValuePrefix+string(c)].(int); found {
		return rv, true
	}
	return UsageValue(u, c), true
}

// UsageReport is the provenance of a response's usage counters together with
// the value the provider reported for each reported counter, in types.Usage
// terms (InputTokens excludes the cache buckets, as the client computes it).
// A streaming client builds it from the usage it receives, apart from the
// types.Usage it returns, so that a later figure in types.Usage (a chunk-count
// fallback, a value an event did not update) does not replace what the
// provider reported. The zero value declares nothing.
type UsageReport struct {
	Provenance UsageProvenance
	values     [5]int
}

func usageCounterIndex(c UsageCounter) int {
	for i, k := range UsageCounters {
		if k == c {
			return i
		}
	}
	return -1
}

// NewUsageReport returns a report with provenance p and, for each counter p
// reports, the value of u's field.
func NewUsageReport(p UsageProvenance, u llmtypes.Usage) UsageReport {
	r := UsageReport{Provenance: p}
	for _, c := range UsageCounters {
		if p.Source(c) == UsageReported {
			r.values[usageCounterIndex(c)] = UsageValue(u, c)
		}
	}
	return r
}

// Report marks a counter reported with the value v.
func (r *UsageReport) Report(c UsageCounter, v int) {
	i := usageCounterIndex(c)
	if i < 0 {
		return
	}
	r.Provenance.Set(c, UsageReported)
	r.values[i] = v
}

// Value returns the reported value of a counter; ok is false when the
// counter is not reported.
func (r UsageReport) Value(c UsageCounter) (v int, ok bool) {
	i := usageCounterIndex(c)
	if i < 0 || r.Provenance.Source(c) != UsageReported {
		return 0, false
	}
	return r.values[i], true
}

// MarkChunkCountFallback marks the counters a stream's chunk-count fallback
// wrote into types.Usage: each one the provider did not report becomes
// estimated when the count is not 0. A counter the provider reported keeps
// its source and reported value, so the fallback in types.Usage does not
// replace what the provider sent.
func (r *UsageReport) MarkChunkCountFallback(chunkCount int, counters ...UsageCounter) {
	if chunkCount == 0 {
		return
	}
	for _, c := range counters {
		if r.Provenance.Source(c) != UsageReported {
			r.Provenance.Set(c, UsageEstimated)
		}
	}
}

// ReportComputedTotal reports an unreported total as the sum of the input and
// output counters, when the provider reported both. The provider sent every
// part, so the sum is a count it implies, not one the client estimated
// (SumSource). A total the provider sent, 0 included, is left as it is.
func (r *UsageReport) ReportComputedTotal() {
	if r.Provenance.Source(UsageTotal) != UsageUnreported ||
		r.Provenance.Source(UsageInput) != UsageReported ||
		r.Provenance.Source(UsageOutput) != UsageReported {
		return
	}
	in, _ := r.Value(UsageInput)
	out, _ := r.Value(UsageOutput)
	r.Report(UsageTotal, in+out)
}

// Merge takes every counter that o reports, with its value; the other
// counters keep their source and value. A stream whose events each carry
// some usage fields merges them in event order, so the latest event that
// carried a counter's field gives its value.
func (r *UsageReport) Merge(o UsageReport) {
	for _, c := range UsageCounters {
		if v, ok := o.Value(c); ok {
			r.Report(c, v)
		}
	}
}

// Apply writes the provenance into md (UsageProvenance.Apply) and, for each
// reported counter whose value differs from u's field, the reported value
// under MetadataUsageValuePrefix. It returns md, possibly allocated.
func (r UsageReport) Apply(md map[string]interface{}, u llmtypes.Usage) map[string]interface{} {
	md = r.Provenance.Apply(md)
	for _, c := range UsageCounters {
		if v, ok := r.Value(c); ok && v != UsageValue(u, c) {
			md[MetadataUsageValuePrefix+string(c)] = v
		}
	}
	return md
}

// CostProvenanceFrom is the CostProvenance of the report a client wrote into
// md with UsageReport.Apply: a reported counter with a MetadataUsageValuePrefix
// value counts as estimated. A wrapper that recomputes the cost from the
// wrapped client's types.Usage (Mistral, HuggingFace) reads it.
func CostProvenanceFrom(md map[string]interface{}) UsageProvenance {
	p := UsageProvenanceFrom(md)
	for _, c := range UsageCounters {
		if _, ok := md[MetadataUsageValuePrefix+string(c)].(int); ok && p.Source(c) == UsageReported {
			p.Set(c, UsageEstimated)
		}
	}
	return p
}

// CostProvenance is the provenance of the figures in u, the ones a cost is
// computed from: a reported counter whose value in u is not the reported one
// counts as estimated (u holds a figure the client computed or kept), so
// MarkCostProvenance flags a cost computed from it.
func (r UsageReport) CostProvenance(u llmtypes.Usage) UsageProvenance {
	p := r.Provenance
	for _, c := range UsageCounters {
		if v, ok := r.Value(c); ok && v != UsageValue(u, c) {
			p.Set(c, UsageEstimated)
		}
	}
	return p
}

// CostRate says what rate a client used to compute CostUSD from usage.
type CostRate uint8

const (
	// CostRatePublished is a rate from the catalog or a client's published
	// rate table.
	CostRatePublished CostRate = iota
	// CostRateSubstitute is a rate of another model, used because none is
	// known for this one (a family default or a fixed fallback).
	CostRateSubstitute
	// CostRateNone means no rate is known; the cost is 0 and means "unknown".
	CostRateNone
	// CostRateFree means the model has no charge (a local model).
	CostRateFree
	// CostRateEstimated is a rate the client estimates for this model, not
	// one the model's provider publishes (for example a rate documented in
	// the client as "estimated"). It is flagged as a substitute rate is.
	CostRateEstimated
)

// MarkCostProvenance sets the cost provenance flags (MetadataCostUnpriced,
// MetadataCostEstimated) for a CostUSD the client computed from usage, and
// returns the metadata map, possibly allocated. It never changes CostUSD.
//
//   - A cost computed from an unreported or estimated counter (inputsMissing)
//     is unpriced, without the estimated flag: the figure it was computed from
//     is not known, whatever the rate.
//   - No known rate: unpriced.
//   - A substitute or estimated rate: unpriced and estimated.
//   - A published rate, or a free model, with every input reported: no flag.
//
// A cost the provider or gateway reported is not computed from usage; do not
// call this for it.
func MarkCostProvenance(md map[string]interface{}, rate CostRate, inputsMissing bool) map[string]interface{} {
	unpriced, estimated := false, false
	switch {
	case inputsMissing && rate != CostRateFree:
		unpriced = true
	case rate == CostRateNone:
		unpriced = true
	case rate == CostRateSubstitute, rate == CostRateEstimated:
		unpriced, estimated = true, true
	}
	if !unpriced {
		return md
	}
	if md == nil {
		md = make(map[string]interface{}, 2)
	}
	md[MetadataCostUnpriced] = true
	if estimated {
		md[MetadataCostEstimated] = true
	} else {
		delete(md, MetadataCostEstimated)
	}
	return md
}

// JSONFields returns the names of the members of a JSON object whose value is
// not null. A provider client uses it to tell a usage field that is absent
// (or null) from one that is present with the value 0. It returns nil for
// input that is not a JSON object.
func JSONFields(data []byte) map[string]bool {
	data = bytes.TrimSpace(data)
	if len(data) == 0 || data[0] != '{' {
		return nil
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return nil
	}
	out := make(map[string]bool, len(members))
	for k, v := range members {
		if !bytes.Equal(bytes.TrimSpace(v), []byte("null")) {
			out[k] = true
		}
	}
	return out
}
