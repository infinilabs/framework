/* Copyright © INFINI Ltd. All rights reserved.
 * Web: https://infinilabs.com
 * Email: hello#infini.ltd */

package pipeline

import (
	"testing"
	"time"

	"infini.sh/framework/core/config"
	"infini.sh/framework/core/event"
	"infini.sh/framework/core/lane"
	"infini.sh/framework/core/param"
	"infini.sh/framework/core/pipeline"
	"infini.sh/framework/core/queue"
	"infini.sh/framework/core/util"
)

// ── fixtures ──────────────────────────────────────────────────────────────

// writingEncodeCodec simulates codecs whose Encode mutates the record
// (documentCodec stamps @timestamp): its Encode writes into Fields before
// serializing. A record has one owner at a time, so this write is legal
// exactly once per owner — the host must not encode a record it has
// already handed to a lane subscriber, or the two writes race.
type writingEncodeCodec struct{}

func (writingEncodeCodec) Name() string      { return "test_write_encode" }
func (writingEncodeCodec) Namespace() string { return "" }

func (writingEncodeCodec) Decode(data []byte) (*event.Event, error) {
	e := &event.Event{Fields: util.MapStr{}, Metadata: event.EventMetadata{Labels: util.MapStr{pipeline.CodecLabel: "test_write_encode"}}}
	_ = util.FromJSONBytes(data, &e.Fields)
	if e.Fields == nil {
		e.Fields = util.MapStr{}
	}
	e.Timestamp = time.Now().UTC()
	return e, nil
}

func (writingEncodeCodec) Encode(rec *event.Event) ([]byte, error) {
	rec.Fields["_encoded_at"] = time.Now().UnixNano() // the racing write
	return util.ToJSONBytes(rec.Fields)
}

func init() {
	pipeline.MustRegisterRecordCodec(writingEncodeCodec{})
}

// laneSink subscribes to a lane and collects the delivered records.
type laneSink struct {
	recs []*event.Event
	done chan struct{}
	// onRecord, when set, runs inside the single subscriber callback —
	// exercises receiver-side work (e.g. a writing Encode) on the
	// subscriber goroutine without a second competing subscriber.
	onRecord func(*event.Event)
}

func subscribe(t *testing.T, name string) *laneSink {
	t.Helper()
	s := &laneSink{done: make(chan struct{}, 64)}
	l := lane.GetOrCreate(lane.LaneConfig{Name: name})
	cancel := l.Subscribe(func(rec *event.Event) {
		if s.onRecord != nil {
			s.onRecord(rec)
		}
		s.recs = append(s.recs, rec)
		s.done <- struct{}{}
	})
	t.Cleanup(cancel)
	// lanes are process-global — a leaked lane surfaces as a carrier row
	// in the metrics-report sweep
	t.Cleanup(func() { _ = lane.Delete(name, true) })
	return s
}

func (s *laneSink) wait(t *testing.T, n int) []*event.Event {
	t.Helper()
	for i := 0; i < n; i++ {
		select {
		case <-s.done:
		case <-time.After(5 * time.Second):
			t.Fatalf("lane received only %d of %d records", len(s.recs), n)
		}
	}
	out := make([]*event.Event, len(s.recs))
	copy(out, s.recs)
	return out
}

func forEachWith(t *testing.T, codec string, chain []interface{}) *ForEachProcessor {
	t.Helper()
	cfgMap := util.MapStr{"processor": chain}
	if codec != "" {
		cfgMap["codec"] = codec
	}
	c, err := config.NewConfigFrom(cfgMap)
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewForEachProcessor(c)
	if err != nil {
		t.Fatalf("NewForEachProcessor: %v", err)
	}
	return p.(*ForEachProcessor)
}

func runForEach(t *testing.T, p *ForEachProcessor, bodies ...string) []queue.Message {
	t.Helper()
	msgs := make([]queue.Message, 0, len(bodies))
	for i, b := range bodies {
		msgs = append(msgs, queue.Message{Data: []byte(b), Size: len(b), Offset: queue.AcquireOffset(int64(i), int64(i)+1)})
	}
	ctx := &pipeline.Context{Context: t.Context()}
	ctx.Set(param.ParaKey("messages"), msgs)
	if err := p.Process(ctx); err != nil {
		t.Fatal(err)
	}
	out, _ := ctx.Get(param.ParaKey("messages")).([]queue.Message)
	return out
}

// ── tests ─────────────────────────────────────────────────────────────────

// The race itself, as a regression gate: the host encodes each record
// after its sub-chain; a codec whose Encode writes (documentCodec stamps
// @timestamp) made that write race with the lane subscriber encoding the
// same record. Delivery hands the record over — the host never touches it
// afterwards. Run with `go test -race`.
func TestDeliveryRace_EncodeAfterEmit(t *testing.T) {
	sink := subscribe(t, t.Name()+"-lane")
	// the subscriber encodes with the same writing codec — the receiver
	// owns the record, its Encode write is legal
	sink.onRecord = func(rec *event.Event) {
		_, _ = writingEncodeCodec{}.Encode(rec)
	}

	p := forEachWith(t, "test_write_encode", []interface{}{
		util.MapStr{"output": util.MapStr{"lane": t.Name() + "-lane"}},
	})
	// enough records to overlap the subscriber with the host's post-emit
	// phase under scheduling jitter
	bodies := make([]string, 0, 64)
	for i := 0; i < 64; i++ {
		bodies = append(bodies, `{"payload":{"message":"m"},"timestamp":"2026-08-18T10:00:00Z"}`)
	}
	msgs := runForEach(t, p, bodies...)
	sink.wait(t, len(bodies))
	for i := range msgs {
		if msgs[i].Data != nil {
			t.Fatalf("record %d: encode-back must not run for a delivered record", i)
		}
	}
}

// Delivery is terminal for the record's chain: successors must not run on
// a record the receiver already owns (their writes would race too), and
// the encode-back empties the record's slot — re-encoding it would
// double-deliver the same record through the batch.
func TestDeliveryRace_SuccessorsAndEncodeBackSkipped(t *testing.T) {
	sink := subscribe(t, t.Name()+"-lane")
	p := forEachWith(t, "", []interface{}{
		util.MapStr{"output": util.MapStr{"lane": t.Name() + "-lane"}},
		util.MapStr{"test_upper": util.MapStr{}},
	})
	msgs := runForEach(t, p, `{"payload":{"message":"x"},"timestamp":"2026-08-18T10:00:00Z"}`)

	recs := sink.wait(t, 1)
	if got, _ := recs[0].Fields["message"]; got != "x" {
		t.Fatalf("successor ran on the delivered record: message=%v", got)
	}
	if msgs[0].Data != nil {
		t.Fatalf("encode-back must empty the delivered record's slot, got %d bytes", len(msgs[0].Data))
	}
}

// A record that did NOT leave the batch is untouched by the fix: it still
// flows through successors and encodes back into its slot.
func TestDeliveryRace_UndeliveredRecordStillEncoded(t *testing.T) {
	p := forEachWith(t, "", []interface{}{
		util.MapStr{"test_upper": util.MapStr{}},
	})
	msgs := runForEach(t, p, `{"payload":{"message":"x"},"timestamp":"2026-08-18T10:00:00Z"}`)
	if len(msgs[0].Data) == 0 {
		t.Fatal("an undelivered record must still encode back into its slot")
	}
}

// A failed Emit keeps sender ownership: the record is NOT delivered, stays
// in its batch slot, and the error path decides — a record the sink never
// accepted must not vanish from the flow.
func TestDeliveryRace_FailedEmitKeepsRecord(t *testing.T) {
	// capacity 1 and no subscriber: the first Emit fills the channel, the
	// output step's Emit blocks; closing the lane mid-block fails it —
	// the deterministic path to a failed single-target send
	l := lane.GetOrCreate(lane.LaneConfig{Name: t.Name() + "-lane", Capacity: 1})
	if err := l.Emit(&event.Event{Fields: util.MapStr{"filler": true}}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lane.Delete(t.Name()+"-lane", true) })

	p := forEachWith(t, "", []interface{}{
		util.MapStr{"output": util.MapStr{"lane": t.Name() + "-lane"}},
	})
	var msgs []queue.Message
	done := make(chan struct{})
	go func() {
		defer close(done)
		msgs = runForEach(t, p, `{"payload":{"message":"x"},"timestamp":"2026-08-18T10:00:00Z"}`)
	}()
	// let the output step reach the blocking Emit, then fail it
	time.Sleep(50 * time.Millisecond)
	_ = l.Close()
	<-done

	if len(msgs) == 0 || msgs[0].Data == nil {
		t.Fatal("record lost: a failed Emit must keep the record in its slot")
	}
}
