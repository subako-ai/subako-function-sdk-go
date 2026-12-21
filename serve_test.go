package subakofn

import (
	"context"
	"fmt"
	"io"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// lines is a connection that reads the messages in in order, then ends, and
// keeps what is written.
type lines struct {
	in      []jsonrpc.Message
	written []jsonrpc.Message
}

func (l *lines) Read(context.Context) (jsonrpc.Message, error) {
	if len(l.in) == 0 {
		return nil, io.EOF
	}
	msg := l.in[0]
	l.in = l.in[1:]
	return msg, nil
}

func (l *lines) Write(_ context.Context, msg jsonrpc.Message) error {
	l.written = append(l.written, msg)
	return nil
}

func (*lines) Close() error      { return nil }
func (*lines) SessionID() string { return "" }

type linesTransport struct{ conn *lines }

func (t linesTransport) Connect(context.Context) (mcp.Connection, error) { return t.conn, nil }

func decode(t *testing.T, line string) jsonrpc.Message {
	t.Helper()
	msg, err := jsonrpc.DecodeMessage([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	return msg
}

func call(t *testing.T, id int, method string, params string) jsonrpc.Message {
	t.Helper()
	return decode(t, fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":%q,"params":%s}`, id, method, params))
}

const meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`

func TestTheTransportAnswersEventsAndPassesTheRestOn(t *testing.T) {
	conn := &lines{in: []jsonrpc.Message{
		call(t, 1, "events/poll", `{"name":"issue.closed",`+meta+`}`),
		call(t, 2, "events/list", `{"cursor":"2",`+meta+`}`),
		call(t, 3, "events/list", `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2025-11-25"}}`),
		call(t, 4, "events/list", `{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}`),
		call(t, 5, "events/poll", `{"name":"tick","cursor":3,`+meta+`}`),
		call(t, 6, "server/discover", `{`+meta+`}`),
	}}
	transport, err := WithEvents(linesTransport{conn}, echo)
	if err != nil {
		t.Fatal(err)
	}
	c, err := transport.Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	passed, err := c.Read(context.Background())
	if err != nil || passed.(*jsonrpc.Request).Method != "server/discover" {
		t.Fatalf("passed %v, %v", passed, err)
	}
	for i, code := range []int64{-32023, -32602, -32022, -32602, -32602} {
		res := conn.written[i].(*jsonrpc.Response)
		if wire, ok := res.Error.(*jsonrpc.Error); !ok || wire.Code != code {
			t.Errorf("answer %d: %v", i+1, res.Error)
		}
	}

	c.Write(context.Background(), decode(t, `{"jsonrpc":"2.0","id":6,"result":{"capabilities":{"tools":{}}}}`))
	c.Write(context.Background(), decode(t, `{"jsonrpc":"2.0","id":9,"result":{"capabilities":{}}}`))
	got := map[int]string{}
	for i, msg := range conn.written[5:] {
		got[i] = string(msg.(*jsonrpc.Response).Result)
	}
	if got[0] != `{"capabilities":{"extensions":{"io.modelcontextprotocol/events":{}},"tools":{}}}` || got[1] != `{"capabilities":{}}` {
		t.Errorf("written %v", got)
	}
}

func TestTwoEventsMayNotShareAName(t *testing.T) {
	if _, err := WithEvents(linesTransport{&lines{}}, echo, echo); err == nil {
		t.Error("no error")
	}
}
