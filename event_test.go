package subakofn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The cases the Rust function SDK's event.rs tests, so the two answer alike.

type watch struct {
	Repo string `json:"repo" jsonschema:"owner/name"`
}

type issue struct {
	Number int `json:"number"`
}

// issues reports issues numbered past the cursor, up to 12, two a poll.
func issues() *Event {
	return NewEvent("issue.opened", "A new issue is opened.",
		func(_ context.Context, w watch) (string, error) {
			if w.Repo == "acme/gone" {
				return "", errors.New("no such repository")
			}
			return "10", nil
		},
		func(_ context.Context, _ watch, cursor string) (Polled[issue], error) {
			since, err := strconv.Atoi(cursor)
			if err != nil {
				return Polled[issue]{}, errors.New("no such cursor")
			}
			var found []Occurred[issue]
			for number := since + 1; number <= 12 && len(found) < 2; number++ {
				found = append(found, Occurred[issue]{ID: fmt.Sprintf("issue-%d", number), Data: issue{number}})
			}
			last := since
			if len(found) > 0 {
				last = found[len(found)-1].Data.Number
			}
			polled := Polled[issue]{Events: found, Cursor: strconv.Itoa(last)}
			if last < 12 {
				polled.More = true
			} else {
				polled.PollAgainIn = 5 * time.Minute
			}
			return polled, nil
		})
}

// echo answers the cursor it is handed and reports nothing.
var echo = NewEvent("tick", "A tick.",
	func(context.Context, watch) (string, error) { return "", nil },
	func(_ context.Context, _ watch, cursor string) (Polled[int], error) {
		return Polled[int]{Cursor: cursor}, nil
	})

var site = json.RawMessage(`{"repo":"acme/site"}`)

func at(seconds int64) time.Time { return time.Unix(seconds, 0) }

func poll(t *testing.T, e *Event, cursor *string) pollResult {
	t.Helper()
	polled, err := e.answer(context.Background(), site, cursor, at(0))
	if err != nil {
		t.Fatalf("poll %v: %v", cursor, err)
	}
	return polled
}

func ptr(s string) *string { return &s }

func waitOf(p pollResult) any {
	if p.NextPollMs == nil {
		return nil
	}
	return *p.NextPollMs
}

func TestAnEventIsListedWithItsArgumentsSchemaAndPolling(t *testing.T) {
	listed, err := json.Marshal(issues().listed())
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	json.Unmarshal(listed, &got)
	if got["name"] != "issue.opened" || got["description"] != "A new issue is opened." || !reflect.DeepEqual(got["delivery"], []any{"poll"}) {
		t.Errorf("listed %v", got)
	}
	schema := got["inputSchema"].(map[string]any)
	if !reflect.DeepEqual(schema["required"], []any{"repo"}) || schema["type"] != "object" {
		t.Errorf("schema %v", schema)
	}
}

func TestAPollWithNoCursorStartsFromNowAndReportsNothing(t *testing.T) {
	got := poll(t, issues(), nil)
	want := pollResult{Events: []map[string]any{}, Cursor: "subako.cursor.v1;quiet=0:10"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestAPollWithACursorReportsWhatHappenedSince(t *testing.T) {
	polled, err := issues().answer(context.Background(), site, ptr("10"), at(86_400))
	if err != nil {
		t.Fatal(err)
	}
	events, _ := json.Marshal(polled.Events)
	want := `[{"data":{"number":11},"eventId":"issue-11","name":"issue.opened","timestamp":"1970-01-02T00:00:00Z"},` +
		`{"data":{"number":12},"eventId":"issue-12","name":"issue.opened","timestamp":"1970-01-02T00:00:00Z"}]`
	if string(events) != want {
		t.Errorf("events %s", events)
	}
	if polled.Cursor != "subako.cursor.v1;quiet=0:12" || waitOf(polled) != int64(300_000) || polled.HasMore {
		t.Errorf("polled %+v", polled)
	}

	earlier := poll(t, issues(), ptr("subako.cursor.v1;quiet=4:8"))
	if earlier.Cursor != "subako.cursor.v1;quiet=0:10" || !earlier.HasMore || earlier.NextPollMs != nil {
		t.Errorf("earlier %+v", earlier)
	}

	// An event that does not back off still counts its quiet polls.
	quiet := poll(t, echo, ptr("subako.cursor.v1;quiet=2:0"))
	if quiet.Cursor != "subako.cursor.v1;quiet=3:0" || quiet.NextPollMs != nil {
		t.Errorf("quiet %+v", quiet)
	}
}

func TestAnEventThatBacksOffWaitsLongerAfterEachQuietPoll(t *testing.T) {
	quietIssues := issues().BackingOff(Backoff{First: 2 * time.Minute, Longest: time.Hour})
	started := poll(t, quietIssues, nil)
	if started.Cursor != "subako.cursor.v1;quiet=0:10" || started.NextPollMs != nil {
		t.Errorf("started %+v", started)
	}
	found := poll(t, quietIssues, &started.Cursor)
	if len(found.Events) != 2 || found.Cursor != "subako.cursor.v1;quiet=0:12" {
		t.Errorf("found %+v", found)
	}
	// The poll itself asks for five minutes, which outranks the backoff while the count goes on.
	quiet := poll(t, quietIssues, &found.Cursor)
	if quiet.Cursor != "subako.cursor.v1;quiet=1:12" || waitOf(quiet) != int64(300_000) {
		t.Errorf("quiet %+v", quiet)
	}
}

func TestABackoffDoublesFromItsFirstWaitToItsLongestAndStartsOver(t *testing.T) {
	ticks := NewEvent("tick", "A tick.",
		func(context.Context, watch) (string, error) { return "idle", nil },
		func(_ context.Context, _ watch, cursor string) (Polled[int], error) {
			if cursor == "new" {
				return Polled[int]{Events: []Occurred[int]{{ID: "t-1", Data: 1}}, Cursor: "idle"}, nil
			}
			return Polled[int]{Cursor: "idle"}, nil
		}).BackingOff(Backoff{First: 2 * time.Minute, Longest: 10 * time.Minute})
	cursor := "subako.cursor.v1;quiet=0:idle"
	var waits []any
	for range 5 {
		polled := poll(t, ticks, &cursor)
		waits = append(waits, waitOf(polled))
		cursor = polled.Cursor
	}
	if want := []any{int64(120_000), int64(240_000), int64(480_000), int64(600_000), int64(600_000)}; !reflect.DeepEqual(waits, want) {
		t.Errorf("waits %v", waits)
	}
	if cursor != "subako.cursor.v1;quiet=5:idle" {
		t.Errorf("cursor %s", cursor)
	}
	found := poll(t, ticks, ptr("subako.cursor.v1;quiet=5:new"))
	if len(found.Events) != 1 || found.NextPollMs != nil || found.Cursor != "subako.cursor.v1;quiet=0:idle" {
		t.Errorf("found %+v", found)
	}
	// A count too long to double is the longest wait, not an overflow.
	longest := poll(t, ticks, ptr(fmt.Sprintf("subako.cursor.v1;quiet=%d:idle", uint32(math.MaxUint32))))
	if waitOf(longest) != int64(600_000) || longest.Cursor != fmt.Sprintf("subako.cursor.v1;quiet=%d:idle", uint32(math.MaxUint32)) {
		t.Errorf("longest %+v", longest)
	}
}

func TestAPackagesCursorIsReadBackAsItWasWrittenWhateverItHolds(t *testing.T) {
	for _, cursor := range []string{"12", "page:2:after", "subako.cursor.v1;quiet=7:inner", "subako.cursor.v1:", ";quiet=9:", ":", "", "行:1"} {
		written := bareHeld(cursor).withQuiet(3)
		if got := readHeld(written.String()); !reflect.DeepEqual(got, written) {
			t.Errorf("%q read back as %+v", cursor, got)
		}
		s := written.String()
		if got := poll(t, echo, &s).Cursor; got != "subako.cursor.v1;quiet=4:"+cursor {
			t.Errorf("%q polled to %q", cursor, got)
		}
	}
	for _, cursor := range []string{
		"10",
		"subako.cursor.v1",
		"subako.cursor.v10:x",
		"subako.cursor.v1;quiet:10",
		"subako.cursor.v1;quiet=1%zz:10",
		"subako.cursor.v1;qu%zzet=1:10",
		"subako.cursor.v1;quiet=1%2:10",
		"subako.cursor.v1quiet=1:10",
	} {
		if got := readHeld(cursor); !reflect.DeepEqual(got, bareHeld(cursor)) {
			t.Errorf("%q read as %+v", cursor, got)
		}
	}
	if readHeld("subako.cursor.v1;quiet=soon:10").quiet() != 0 || readHeld("subako.cursor.v1:10").quiet() != 0 {
		t.Error("a count that is no count is not none")
	}
	// A longest wait shorter than the first is the first.
	short := Backoff{First: 2 * time.Minute, Longest: time.Second}
	if wait, ok := short.wait(4); !ok || wait != 2*time.Minute {
		t.Errorf("short wait %v", wait)
	}
	if _, ok := short.wait(0); ok {
		t.Error("a wait after a poll that found something")
	}
}

func TestWhatIsKeptBesideACursorIsKeptByNameAndOutlivesWhatDoesNotKnowIt(t *testing.T) {
	kept := map[string]string{"quiet": "2", "a;b": "x=y:z", "pct": "100%", "empty": ""}
	h := held{kept: kept, cursor: "page:2"}
	if got := h.String(); got != "subako.cursor.v1;a%3Bb=x%3Dy%3Az;empty=;pct=100%25;quiet=2:page:2" {
		t.Errorf("spelled %s", got)
	}
	if got := readHeld(h.String()); !reflect.DeepEqual(got, h) {
		t.Errorf("read back %+v", got)
	}
	_, err := issues().answer(context.Background(), site, ptr(h.String()), at(0))
	if failed := asPollError(err); failed.kind != pollFailed || failed.message != "no such cursor" {
		t.Errorf("err %v", err)
	}
	s := h.String()
	read := readHeld(poll(t, echo, &s).Cursor)
	if read.cursor != "page:2" || read.quiet() != 3 || read.kept["a;b"] != "x=y:z" || len(read.kept) != len(kept) {
		t.Errorf("read %+v", read)
	}
	if !maps.Equal(kept, map[string]string{"quiet": "2", "a;b": "x=y:z", "pct": "100%", "empty": ""}) {
		t.Error("polling changed what it was handed")
	}
}

func TestAnOccurrenceKeepsTheTimeItNames(t *testing.T) {
	named := NewEvent("tick", "A tick.",
		func(context.Context, struct{}) (string, error) { return "0", nil },
		func(context.Context, struct{}, string) (Polled[int], error) {
			return Polled[int]{Events: []Occurred[int]{{ID: "t-1", Data: 1, At: "2026-01-01T00:00:00Z"}}, Cursor: "1"}, nil
		})
	polled, err := named.answer(context.Background(), nil, ptr("0"), at(0))
	if err != nil || polled.Events[0]["timestamp"] != "2026-01-01T00:00:00Z" {
		t.Errorf("events %v, %v", polled.Events, err)
	}
}

func TestArgumentsTheEventDoesNotTakeAreToldApartFromItsOwnFailures(t *testing.T) {
	for _, c := range []struct {
		args    string
		cursor  *string
		kind    pollErrorKind
		message string
	}{
		{`{}`, nil, pollInvalidArguments, "repo"},
		{`{"repo":7}`, ptr("10"), pollInvalidArguments, "repo"},
		{`{"repo":"acme/gone"}`, nil, pollFailed, "no such repository"},
		{`{"repo":"acme/site"}`, ptr("soon"), pollFailed, "no such cursor"},
	} {
		_, err := issues().answer(context.Background(), json.RawMessage(c.args), c.cursor, at(0))
		failed := asPollError(err)
		if err == nil || failed.kind != c.kind || !strings.Contains(failed.message, c.message) {
			t.Errorf("%s: %v", c.args, err)
		}
	}
}

func TestDataThatIsNotJSONFailsThePoll(t *testing.T) {
	broken := NewEvent("tick", "A tick.",
		func(context.Context, struct{}) (string, error) { return "0", nil },
		func(context.Context, struct{}, string) (Polled[func()], error) {
			return Polled[func()]{Events: []Occurred[func()]{{ID: "t-1", Data: func() {}}}, Cursor: "1"}, nil
		})
	_, err := broken.answer(context.Background(), nil, ptr("0"), at(0))
	if !strings.HasPrefix(asPollError(err).message, "an event's data is not JSON") {
		t.Errorf("err %v", err)
	}
}

func TestAClockReadsAsAUTCTimestamp(t *testing.T) {
	for seconds, want := range map[int64]string{
		0:             "1970-01-01T00:00:00Z",
		951_782_400:   "2000-02-29T00:00:00Z",
		951_868_799:   "2000-02-29T23:59:59Z",
		1_767_225_600: "2026-01-01T00:00:00Z",
		1_798_761_599: "2026-12-31T23:59:59Z",
		4_107_542_400: "2100-03-01T00:00:00Z",
		-1:            "1970-01-01T00:00:00Z",
	} {
		if got := rfc3339(at(seconds)); got != want {
			t.Errorf("%d: %s", seconds, got)
		}
	}
	if got := rfc3339(time.Unix(1, 500_000_000)); got != "1970-01-01T00:00:01Z" {
		t.Errorf("a fraction: %s", got)
	}
}

func TestAnInputThatIsNotAnObjectPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("no panic")
		}
	}()
	NewEvent("x", "", func(context.Context, string) (string, error) { return "", nil },
		func(context.Context, string, string) (Polled[int], error) { return Polled[int]{}, nil })
}
