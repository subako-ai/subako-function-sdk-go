package subakofn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
)

// Occurred is one occurrence of an event: what happened, under an ID that is
// the same each time the same occurrence is reported, so a poll asked again
// from the same cursor is recognized. At is when it happened, as an RFC 3339
// timestamp; left empty, it is when the poll that found it ran.
type Occurred[D any] struct {
	ID   string
	Data D
	At   string
}

// Polled is what a poll found: the occurrences since the cursor it was
// handed, and the cursor the next poll starts from.
type Polled[D any] struct {
	Events []Occurred[D]
	Cursor string
	// PollAgainIn asks that the next poll wait this long. Subako polls no
	// sooner than its own floor, whatever this says. It outranks the event's
	// Backoff for this one poll.
	PollAgainIn time.Duration
	// More says more occurrences are waiting past the cursor.
	More bool
}

// Backoff has a subscription polled less often the longer nothing happens on
// it: it waits First after a poll that found nothing, twice as long after
// each one more in a row, and never longer than Longest. A poll that finds
// something starts it over.
type Backoff struct {
	First   time.Duration
	Longest time.Duration
}

// wait is the wait after quiet polls in a row found nothing; false after one
// that found something.
func (b Backoff) wait(quiet uint32) (time.Duration, bool) {
	if quiet == 0 {
		return 0, false
	}
	longest := max(b.Longest, b.First)
	wait := b.First
	for range min(quiet-1, 64) {
		if wait > longest/2 {
			return longest, true
		}
		wait *= 2
	}
	return min(wait, longest), true
}

// Event is one event a package offers, in MCP's Events extension: something
// a session subscribes to and is told of later, with nobody calling a tool.
// [NewEvent] makes one; [Serve] offers it.
type Event struct {
	name        string
	description string
	inputSchema *jsonschema.Schema
	resolved    *jsonschema.Resolved
	start       func(ctx context.Context, args json.RawMessage) (string, error)
	poll        func(ctx context.Context, args json.RawMessage, cursor string, now time.Time) (pollResult, error)
	backoff     *Backoff
}

// NewEvent makes the event name, whose subscriptions are narrowed by an In,
// a struct whose JSON Schema is inferred as a tool's input is.
//
// Subako runs start once when a session subscribes; it answers the cursor
// that means "from now" and reports nothing that already happened. From then
// on Subako runs poll with the cursor the run before answered, and sends the
// session what it reports. An error from start refuses the subscription, and
// the agent reads its message; one from poll fails that poll, which is asked
// again later with the same cursor.
func NewEvent[In, D any](
	name, description string,
	start func(ctx context.Context, in In) (string, error),
	poll func(ctx context.Context, in In, cursor string) (Polled[D], error),
) *Event {
	schema, err := jsonschema.ForType(reflect.TypeFor[In](), &jsonschema.ForOptions{})
	if err != nil {
		panic(fmt.Sprintf("NewEvent: event %q: %v", name, err))
	}
	if schema.Type != "object" {
		panic(fmt.Sprintf("NewEvent: event %q: its input must be a struct or a map, whose schema is an object", name))
	}
	resolved, err := schema.Resolve(&jsonschema.ResolveOptions{ValidateDefaults: true})
	if err != nil {
		panic(fmt.Sprintf("NewEvent: event %q: %v", name, err))
	}
	e := &Event{name: name, description: description, inputSchema: schema, resolved: resolved}
	e.start = func(ctx context.Context, args json.RawMessage) (string, error) {
		in, err := arguments[In](resolved, args)
		if err != nil {
			return "", err
		}
		cursor, err := start(ctx, in)
		if err != nil {
			return "", &pollError{kind: pollFailed, message: err.Error()}
		}
		return cursor, nil
	}
	e.poll = func(ctx context.Context, args json.RawMessage, cursor string, now time.Time) (pollResult, error) {
		in, err := arguments[In](resolved, args)
		if err != nil {
			return pollResult{}, err
		}
		polled, err := poll(ctx, in, cursor)
		if err != nil {
			return pollResult{}, &pollError{kind: pollFailed, message: err.Error()}
		}
		return erase(name, polled, now)
	}
	return e
}

// BackingOff has a subscription to e polled less often the longer it stays
// quiet, as b says, without poll keeping count: each poll is charged for,
// and a subscription goes on until it is ended.
func (e *Event) BackingOff(b Backoff) *Event {
	backed := *e
	backed.backoff = &b
	return &backed
}

// Name is what a subscription names the event by.
func (e *Event) Name() string { return e.name }

// listed is the event as the extension's events/list describes one.
func (e *Event) listed() map[string]any {
	return map[string]any{
		"name":        e.name,
		"description": e.description,
		"inputSchema": e.inputSchema,
		"delivery":    []string{"poll"},
	}
}

type pollErrorKind int

const (
	pollInvalidArguments pollErrorKind = iota
	pollFailed
)

// pollError is why a poll has no answer.
type pollError struct {
	kind    pollErrorKind
	message string
}

func (e *pollError) Error() string { return e.message }

// pollResult is the extension's events/poll result.
type pollResult struct {
	Events     []map[string]any `json:"events"`
	Cursor     string           `json:"cursor"`
	HasMore    bool             `json:"hasMore"`
	Truncated  bool             `json:"truncated"`
	NextPollMs *int64           `json:"nextPollMs,omitempty"`
	ResultType string           `json:"resultType,omitempty"`
}

// answer answers a poll: a subscription's first, which carries no cursor, by
// start, and every other by poll. The cursor it answers carries the count of
// quiet polls beside the package's own, and the one it is handed is read back
// into the two.
func (e *Event) answer(ctx context.Context, args json.RawMessage, cursor *string, now time.Time) (pollResult, error) {
	if cursor == nil {
		started, err := e.start(ctx, args)
		if err != nil {
			return pollResult{}, err
		}
		// Nothing has been polled for yet, so nothing is counted.
		return pollResult{Events: []map[string]any{}, Cursor: bareHeld(started).withQuiet(0).String()}, nil
	}
	held := readHeld(*cursor)
	answered, err := e.poll(ctx, args, held.cursor, now)
	if err != nil {
		return pollResult{}, err
	}
	return pace(e.backoff, answered, held), nil
}

func arguments[In any](resolved *jsonschema.Resolved, args json.RawMessage) (In, error) {
	var in In
	var given map[string]any
	if len(args) > 0 && string(args) != "null" {
		if err := json.Unmarshal(args, &given); err != nil {
			return in, &pollError{kind: pollInvalidArguments, message: fmt.Sprintf("invalid arguments: %v", err)}
		}
	}
	if given == nil {
		given = map[string]any{}
	}
	if err := resolved.Validate(given); err != nil {
		return in, &pollError{kind: pollInvalidArguments, message: fmt.Sprintf("invalid arguments: %v", err)}
	}
	if err := resolved.ApplyDefaults(&given); err != nil {
		return in, &pollError{kind: pollInvalidArguments, message: fmt.Sprintf("invalid arguments: %v", err)}
	}
	data, err := json.Marshal(given)
	if err == nil {
		err = json.Unmarshal(data, &in)
	}
	if err != nil {
		return in, &pollError{kind: pollInvalidArguments, message: fmt.Sprintf("invalid arguments: %v", err)}
	}
	return in, nil
}

func erase[D any](name string, polled Polled[D], now time.Time) (pollResult, error) {
	events := make([]map[string]any, 0, len(polled.Events))
	for _, occurred := range polled.Events {
		data, err := json.Marshal(occurred.Data)
		if err != nil {
			return pollResult{}, &pollError{kind: pollFailed, message: fmt.Sprintf("an event's data is not JSON: %v", err)}
		}
		at := occurred.At
		if at == "" {
			at = rfc3339(now)
		}
		events = append(events, map[string]any{
			"eventId":   occurred.ID,
			"name":      name,
			"timestamp": at,
			"data":      json.RawMessage(data),
		})
	}
	result := pollResult{Events: events, Cursor: polled.Cursor, HasMore: polled.More}
	if polled.PollAgainIn > 0 {
		ms := polled.PollAgainIn.Milliseconds()
		result.NextPollMs = &ms
	}
	return result, nil
}

// pace is answered as Subako is handed it: its cursor with what held kept
// beside it, the count of polls in a row that found nothing brought up to
// this one, and, where the event backs off, the wait the count asks for
// unless the poll named one.
func pace(backoff *Backoff, answered pollResult, held held) pollResult {
	var quiet uint32
	if len(answered.Events) == 0 && !answered.HasMore {
		quiet = held.quiet()
		if quiet < ^uint32(0) {
			quiet++
		}
	}
	answered.Cursor = held.withCursor(answered.Cursor).withQuiet(quiet).String()
	if answered.NextPollMs == nil && backoff != nil {
		if wait, ok := backoff.wait(quiet); ok {
			ms := wait.Milliseconds()
			answered.NextPollMs = &ms
		}
	}
	return answered
}

// held is an event's cursor as Subako holds it: the package's own cursor,
// and what this SDK keeps beside it between polls, by name, as the Rust
// function SDK keeps it.
//
// It is spelled as the mark, then ";name=value" for each thing kept, then a
// colon and the package's cursor as it stands. A name or a value spells %,
// ;, : and = as %25, %3B, %3A and %3D, so the first colon past the mark ends
// what is kept, and whatever follows it is the package's.
type held struct {
	kept   map[string]string
	cursor string
}

const (
	heldMark  = "subako.cursor.v1"
	heldQuiet = "quiet"
)

func bareHeld(cursor string) held { return held{kept: map[string]string{}, cursor: cursor} }

// readHeld reads a cursor Subako handed back. One this SDK did not write is
// taken as the package's own, with nothing kept.
func readHeld(cursor string) held {
	if rest, ok := strings.CutPrefix(cursor, heldMark); ok {
		if spelled, own, ok := strings.Cut(rest, ":"); ok {
			if kept, ok := readKept(spelled); ok {
				return held{kept: kept, cursor: own}
			}
		}
	}
	return bareHeld(cursor)
}

func readKept(spelled string) (map[string]string, bool) {
	kept := map[string]string{}
	pairs, ok := strings.CutPrefix(spelled, ";")
	if !ok {
		return kept, spelled == ""
	}
	for pair := range strings.SplitSeq(pairs, ";") {
		name, value, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, false
		}
		name, okName := unescaped(name)
		value, okValue := unescaped(value)
		if !okName || !okValue {
			return nil, false
		}
		kept[name] = value
	}
	return kept, true
}

var quietCount = regexp.MustCompile(`^\+?[0-9]+$`)

// quiet is how many polls in a row have found nothing; none where no count
// is kept, or what is kept is no count.
func (h held) quiet() uint32 {
	quiet := h.kept[heldQuiet]
	if !quietCount.MatchString(quiet) {
		return 0
	}
	n, err := strconv.ParseUint(strings.TrimPrefix(quiet, "+"), 10, 32)
	if err != nil {
		return 0
	}
	return uint32(n)
}

func (h held) withQuiet(quiet uint32) held {
	kept := make(map[string]string, len(h.kept)+1)
	for name, value := range h.kept {
		kept[name] = value
	}
	kept[heldQuiet] = strconv.FormatUint(uint64(quiet), 10)
	return held{kept: kept, cursor: h.cursor}
}

func (h held) withCursor(cursor string) held { return held{kept: h.kept, cursor: cursor} }

func (h held) String() string {
	names := make([]string, 0, len(h.kept))
	for name := range h.kept {
		names = append(names, name)
	}
	// Go compares strings by their bytes, as the Rust SDK's BTreeMap orders them.
	slices.Sort(names)
	var b strings.Builder
	b.WriteString(heldMark)
	for _, name := range names {
		b.WriteString(";" + escaped(name) + "=" + escaped(h.kept[name]))
	}
	b.WriteString(":" + h.cursor)
	return b.String()
}

var escaper = strings.NewReplacer("%", "%25", ";", "%3B", ":", "%3A", "=", "%3D")

func escaped(text string) string { return escaper.Replace(text) }

// unescaped is what escaped spelled; false for a % it would not have written.
func unescaped(text string) (string, bool) {
	parts := strings.Split(text, "%")
	var b strings.Builder
	b.WriteString(parts[0])
	for _, part := range parts[1:] {
		if len(part) < 2 {
			return "", false
		}
		switch part[:2] {
		case "25":
			b.WriteByte('%')
		case "3B":
			b.WriteByte(';')
		case "3A":
			b.WriteByte(':')
		case "3D":
			b.WriteByte('=')
		default:
			return "", false
		}
		b.WriteString(part[2:])
	}
	return b.String(), true
}

// rfc3339 is at as an RFC 3339 timestamp in UTC, to the second. A clock
// before 1970 reads as 1970.
func rfc3339(at time.Time) string {
	if at.Before(time.Unix(0, 0)) {
		at = time.Unix(0, 0)
	}
	return at.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05Z")
}

// asPollError is err as a pollError, or one failing the poll with its message.
func asPollError(err error) *pollError {
	var polled *pollError
	if errors.As(err, &polled) {
		return polled
	}
	return &pollError{kind: pollFailed, message: err.Error()}
}
