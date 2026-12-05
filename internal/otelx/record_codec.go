package otelx

import (
	"bytes"
	"context"
	"encoding/gob"
	"fmt"
	"time"

	"go.opentelemetry.io/otel/attribute"
	olog "go.opentelemetry.io/otel/log"
	logsdk "go.opentelemetry.io/otel/sdk/log"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/trace"
)

// Version the disk format independently of the SDK's private Record layout.
type diskRecord struct {
	Version                                              int
	Timestamp, Observed                                  time.Time
	Severity                                             olog.Severity
	SeverityText, EventName                              string
	Body                                                 diskValue
	Attributes, Resource, ScopeAttributes                []diskAttribute
	ResourceSchema, ScopeName, ScopeVersion, ScopeSchema string
	TraceID                                              trace.TraceID
	SpanID                                               trace.SpanID
	TraceFlags                                           trace.TraceFlags
}

type diskValue struct{ Data any }
type diskAttribute struct {
	Key   attribute.Key
	Value diskValue
}

func init() {
	for _, v := range []any{[]bool{}, []int64{}, []float64{}, []string{}, []diskValue{}, []diskAttribute{}} {
		gob.Register(v)
	}
}

func packValue(v attribute.Value) diskValue {
	switch v.Type() {
	case attribute.SLICE:
		values := make([]diskValue, 0, len(v.AsSlice()))
		for _, item := range v.AsSlice() {
			values = append(values, packValue(item))
		}
		return diskValue{values}
	case attribute.MAP:
		return diskValue{packAttributes(v.AsMap())}
	default:
		return diskValue{v.AsInterface()}
	}
}

func packAttributes(attrs []attribute.KeyValue) []diskAttribute {
	result := make([]diskAttribute, 0, len(attrs))
	for _, kv := range attrs {
		result = append(result, diskAttribute{kv.Key, packValue(kv.Value)})
	}
	return result
}

func unpackValue(v diskValue) (attribute.Value, error) {
	switch x := v.Data.(type) {
	case nil:
		return attribute.Value{}, nil
	case bool:
		return attribute.BoolValue(x), nil
	case int64:
		return attribute.Int64Value(x), nil
	case float64:
		return attribute.Float64Value(x), nil
	case string:
		return attribute.StringValue(x), nil
	case []byte:
		return attribute.ByteSliceValue(x), nil
	case []bool:
		return attribute.BoolSliceValue(x), nil
	case []int64:
		return attribute.Int64SliceValue(x), nil
	case []float64:
		return attribute.Float64SliceValue(x), nil
	case []string:
		return attribute.StringSliceValue(x), nil
	case []diskValue:
		values := make([]attribute.Value, 0, len(x))
		for _, item := range x {
			value, err := unpackValue(item)
			if err != nil {
				return attribute.Value{}, err
			}
			values = append(values, value)
		}
		return attribute.SliceValue(values...), nil
	case []diskAttribute:
		attrs, err := unpackAttributes(x)
		return attribute.MapValue(attrs...), err
	default:
		return attribute.Value{}, fmt.Errorf("unknown stored attribute type %T", x)
	}
}

func unpackAttributes(attrs []diskAttribute) ([]attribute.KeyValue, error) {
	result := make([]attribute.KeyValue, 0, len(attrs))
	for _, kv := range attrs {
		value, err := unpackValue(kv.Value)
		if err != nil {
			return nil, err
		}
		result = append(result, attribute.KeyValue{Key: kv.Key, Value: value})
	}
	return result, nil
}

func encodeRecord(r *logsdk.Record) ([]byte, error) {
	attrs := make([]attribute.KeyValue, 0, r.AttributesLen())
	r.WalkAttributes(func(kv attribute.KeyValue) bool { attrs = append(attrs, kv); return true })
	scope := r.InstrumentationScope()
	d := diskRecord{Version: 1, Timestamp: r.Timestamp(), Observed: r.ObservedTimestamp(),
		Severity: r.Severity(), SeverityText: r.SeverityText(), EventName: r.EventName(),
		Body: packValue(r.Body()), Attributes: packAttributes(attrs), Resource: packAttributes(r.Resource().Attributes()),
		ResourceSchema: r.Resource().SchemaURL(), ScopeName: scope.Name, ScopeVersion: scope.Version,
		ScopeSchema: scope.SchemaURL, ScopeAttributes: packAttributes(scope.Attributes.ToSlice()),
		TraceID: r.TraceID(), SpanID: r.SpanID(), TraceFlags: r.TraceFlags()}
	var buf bytes.Buffer
	err := gob.NewEncoder(&buf).Encode(d)
	return buf.Bytes(), err
}

// Reconstruct through a private provider: SDK Record resource/scope fields are
// intentionally private. Never install this provider globally or emit to OTLP.
func decodeRecord(data []byte) (logsdk.Record, error) {
	var d diskRecord
	if err := gob.NewDecoder(bytes.NewReader(data)).Decode(&d); err != nil {
		return logsdk.Record{}, err
	}
	if d.Version != 1 {
		return logsdk.Record{}, fmt.Errorf("unsupported spool format %d", d.Version)
	}
	body, err := unpackValue(d.Body)
	if err != nil {
		return logsdk.Record{}, err
	}
	attrs, err := unpackAttributes(d.Attributes)
	if err != nil {
		return logsdk.Record{}, err
	}
	res, err := unpackAttributes(d.Resource)
	if err != nil {
		return logsdk.Record{}, err
	}
	scope, err := unpackAttributes(d.ScopeAttributes)
	if err != nil {
		return logsdk.Record{}, err
	}
	capture := &recordCapture{}
	provider := logsdk.NewLoggerProvider(logsdk.WithProcessor(capture),
		logsdk.WithResource(resource.NewWithAttributes(d.ResourceSchema, res...)), logsdk.WithAttributeCountLimit(-1), logsdk.WithAttributeValueLengthLimit(-1))
	var r olog.Record
	r.SetBody(body)
	r.SetTimestamp(d.Timestamp)
	r.SetObservedTimestamp(d.Observed)
	r.SetSeverity(d.Severity)
	r.SetSeverityText(d.SeverityText)
	r.SetEventName(d.EventName)
	r.AddAttributes(attrs...)
	ctx := trace.ContextWithSpanContext(context.Background(), trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: d.TraceID, SpanID: d.SpanID, TraceFlags: d.TraceFlags}))
	provider.Logger(d.ScopeName, olog.WithInstrumentationVersion(d.ScopeVersion), olog.WithSchemaURL(d.ScopeSchema),
		olog.WithInstrumentationAttributes(scope...)).Emit(ctx, r)
	_ = provider.Shutdown(context.Background())
	return capture.record, nil
}

type recordCapture struct{ record logsdk.Record }

func (*recordCapture) Enabled(context.Context, logsdk.EnabledParameters) bool { return true }
func (c *recordCapture) OnEmit(_ context.Context, r *logsdk.Record) error {
	c.record = r.Clone()
	return nil
}
func (*recordCapture) ForceFlush(context.Context) error { return nil }
func (*recordCapture) Shutdown(context.Context) error   { return nil }
