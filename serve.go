package subakofn

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Serve answers MCP requests on stdin until it ends, then returns. A server
// that fails exits the program with status 1.
//
// The official SDK does not serve MCP's Events extension, so Serve answers
// events/list and events/poll from events itself, and adds the extension to
// the server's server/discover answer.
func Serve(server *mcp.Server, events ...*Event) {
	transport, err := WithEvents(Transport(), events...)
	if err == nil {
		err = server.Run(context.Background(), transport)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

// WithEvents is transport answering events/list and events/poll from events
// before the server sees them, and declaring the Events extension in the
// server's server/discover answer. With no events it is transport.
func WithEvents(transport mcp.Transport, events ...*Event) (mcp.Transport, error) {
	if len(events) == 0 {
		return transport, nil
	}
	byName := make(map[string]*Event, len(events))
	for _, e := range events {
		if _, ok := byName[e.name]; ok {
			return nil, fmt.Errorf("two events are named %s", e.name)
		}
		byName[e.name] = e
	}
	return eventsTransport{transport, events, byName}, nil
}

const (
	revision              = "2026-07-28"
	protocolVersionKey    = "io.modelcontextprotocol/protocolVersion"
	clientCapabilitiesKey = "io.modelcontextprotocol/clientCapabilities"
	eventsExtension       = "io.modelcontextprotocol/events"
	// The Events extension's NotFound.
	codeNotFound                   = -32023
	codeUnsupportedProtocolVersion = -32022
)

type eventsTransport struct {
	mcp.Transport
	events []*Event
	byName map[string]*Event
}

func (t eventsTransport) Connect(ctx context.Context) (mcp.Connection, error) {
	conn, err := t.Transport.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &eventsConn{Connection: conn, transport: t, discovering: map[any]bool{}, now: time.Now}, nil
}

type eventsConn struct {
	mcp.Connection
	transport eventsTransport
	// server/discover requests the server has yet to answer, which the
	// SDK's reading and writing goroutines share.
	mu          sync.Mutex
	discovering map[any]bool
	now         func() time.Time
}

// Read hands the server every message but the Events extension's requests,
// which it answers itself.
func (c *eventsConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	for {
		msg, err := c.Connection.Read(ctx)
		if err != nil {
			return nil, err
		}
		req, ok := msg.(*jsonrpc.Request)
		if !ok || !req.IsCall() {
			return msg, nil
		}
		switch req.Method {
		case "events/list", "events/poll":
			if err := c.Connection.Write(ctx, c.answer(ctx, req)); err != nil {
				return nil, err
			}
		case "server/discover":
			c.mu.Lock()
			c.discovering[req.ID.Raw()] = true
			c.mu.Unlock()
			return msg, nil
		default:
			return msg, nil
		}
	}
}

// Write adds the Events extension to the server's server/discover answer.
func (c *eventsConn) Write(ctx context.Context, msg jsonrpc.Message) error {
	if res, ok := msg.(*jsonrpc.Response); ok && c.answersDiscover(res.ID) {
		if res.Error == nil {
			extended, err := withExtension(res.Result)
			if err != nil {
				return err
			}
			msg = &jsonrpc.Response{ID: res.ID, Result: extended}
		}
	}
	return c.Connection.Write(ctx, msg)
}

// answersDiscover says whether id is a server/discover request's, and
// forgets it.
func (c *eventsConn) answersDiscover(id jsonrpc.ID) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	discovering := c.discovering[id.Raw()]
	delete(c.discovering, id.Raw())
	return discovering
}

func withExtension(result json.RawMessage) (json.RawMessage, error) {
	var fields map[string]any
	decoder := json.NewDecoder(bytes.NewReader(result))
	decoder.UseNumber()
	if err := decoder.Decode(&fields); err != nil {
		return nil, fmt.Errorf("read the server's server/discover answer: %w", err)
	}
	capabilities, _ := fields["capabilities"].(map[string]any)
	if capabilities == nil {
		capabilities = map[string]any{}
	}
	extensions, _ := capabilities["extensions"].(map[string]any)
	if extensions == nil {
		extensions = map[string]any{}
	}
	extensions[eventsExtension] = map[string]any{}
	capabilities["extensions"] = extensions
	fields["capabilities"] = capabilities
	return json.Marshal(fields)
}

type eventsParams struct {
	Name      *string         `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
	Cursor    *string         `json:"cursor"`
	Meta      map[string]any  `json:"_meta"`
}

// answer is the response to an events/list or events/poll request.
func (c *eventsConn) answer(ctx context.Context, req *jsonrpc.Request) *jsonrpc.Response {
	refuse := func(code int64, message string, data any) *jsonrpc.Response {
		wire := &jsonrpc.Error{Code: code, Message: message}
		if data != nil {
			wire.Data, _ = json.Marshal(data)
		}
		return &jsonrpc.Response{ID: req.ID, Error: wire}
	}
	var params eventsParams
	var cursorField struct {
		Cursor json.RawMessage `json:"cursor"`
	}
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &cursorField); err != nil {
			return refuse(jsonrpc.CodeInvalidParams, fmt.Sprintf("invalid %s params: %v", req.Method, err), nil)
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return refuse(jsonrpc.CodeInvalidParams, fmt.Sprintf("invalid %s params: %v", req.Method, err), nil)
		}
	}
	version, _ := params.Meta[protocolVersionKey].(string)
	switch {
	case version == "":
		return refuse(jsonrpc.CodeInvalidParams, fmt.Sprintf("missing _meta %s; this server speaks MCP %s", protocolVersionKey, revision), nil)
	case version != revision:
		return refuse(codeUnsupportedProtocolVersion, "Unsupported protocol version",
			map[string]any{"supported": []string{revision}, "requested": version})
	}
	if _, ok := params.Meta[clientCapabilitiesKey].(map[string]any); !ok {
		return refuse(jsonrpc.CodeInvalidParams, fmt.Sprintf("missing _meta %s; this server speaks MCP %s", clientCapabilitiesKey, revision), nil)
	}
	var result any
	switch req.Method {
	case "events/list":
		// Every event is on the first page, as every tool is.
		if cursorField.Cursor != nil {
			return refuse(jsonrpc.CodeInvalidParams, "no such cursor", nil)
		}
		listed := make([]map[string]any, 0, len(c.transport.events))
		for _, e := range c.transport.events {
			listed = append(listed, e.listed())
		}
		result = map[string]any{"events": listed, "resultType": "complete"}
	default:
		if params.Name == nil {
			return refuse(jsonrpc.CodeInvalidParams, "invalid events/poll params: name is not a string", nil)
		}
		e, ok := c.transport.byName[*params.Name]
		if !ok {
			return refuse(codeNotFound, "unknown event: "+*params.Name, nil)
		}
		polled, err := e.answer(ctx, params.Arguments, params.Cursor, c.now())
		if err != nil {
			failed := asPollError(err)
			switch failed.kind {
			case pollInvalidArguments:
				return refuse(jsonrpc.CodeInvalidParams, failed.message, nil)
			default:
				return refuse(jsonrpc.CodeInternalError, failed.message, nil)
			}
		}
		polled.ResultType = "complete"
		result = polled
	}
	fields, err := json.Marshal(result)
	if err != nil {
		return refuse(jsonrpc.CodeInternalError, err.Error(), nil)
	}
	return &jsonrpc.Response{ID: req.ID, Result: fields}
}
