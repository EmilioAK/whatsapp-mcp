package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"example.local/whatsapp-mcp/internal/archive"
	"example.local/whatsapp-mcp/internal/broker"
	"example.local/whatsapp-mcp/internal/link"
	"example.local/whatsapp-mcp/internal/monitor"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func liveServer(runner string) *mcp.Server {
	service := link.New(link.Socket)
	slots := make(chan struct{}, 2)
	server := mcp.NewServer(&mcp.Implementation{Name: "whatsapp", Version: monitor.Version}, nil)
	mcp.AddTool(server, &mcp.Tool{Name: "health", Description: "Read current service health without reading any chats. Returns WhatsApp connection, authentication, synchronization and database checks, disk space, tunnel and installed software versions. Healthy or intentionally paused needs no outage alert. A quiet inbox or old lastIndexWrite alone does not mean sync failed.", Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true, DestructiveHint: new(false), OpenWorldHint: new(false)}},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, monitor.Report, error) {
			report := monitor.Read(monitor.File, time.Now())
			fmt.Fprintf(os.Stderr, "health status=%s\n", report.Status)
			return nil, report, nil
		})
	mcp.AddTool(server, &mcp.Tool{Name: "execute", Description: liveHelp, Annotations: &mcp.ToolAnnotations{
		ReadOnlyHint: true, DestructiveHint: new(false), OpenWorldHint: new(false),
	}}, func(ctx context.Context, _ *mcp.CallToolRequest, in input) (res *mcp.CallToolResult, out output, err error) {
		defer func() {
			fmt.Fprintf(os.Stderr, "execute whatsapp ok=%t queries=%d rows=%d\n", err == nil, out.Queries, out.Rows)
		}()
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			return nil, output{}, errors.New("Both workers are busy. Try again shortly.")
		}
		st, err := service.Check(ctx)
		if err != nil {
			return nil, output{}, err
		}
		a, err := archive.Snapshot(ctx, st.Path(), st.Index)
		if err != nil {
			return nil, output{}, err
		}
		defer a.Close()
		r, err := broker.New(a, runner).Execute(ctx, in.Code)
		if err != nil {
			return nil, output{}, err
		}
		end, err := service.Check(ctx)
		if err != nil || end.Epoch != st.Epoch || end.Index != st.Index {
			return nil, output{}, link.Closed
		}
		var data any
		if json.Unmarshal(r.Value, &data) != nil {
			return nil, output{}, errors.New("result was not JSON")
		}
		return nil, output{"whatsapp", a.Now(), data, r.Queries, r.Rows}, nil
	})
	addAttachment(server, service)
	addOperations(server, service)
	mcp.AddTool(server, &mcp.Tool{Name: "whatsapp_action", Description: actionHelp, Annotations: &mcp.ToolAnnotations{
		ReadOnlyHint: false, DestructiveHint: new(true), OpenWorldHint: new(true), IdempotentHint: false,
	}}, func(ctx context.Context, _ *mcp.CallToolRequest, in link.Action) (*mcp.CallToolResult, link.Result, error) {
		result, err := service.Apply(ctx, in)
		fmt.Fprintf(os.Stderr, "whatsapp_action ok=%t\n", err == nil)
		return nil, result, err
	})
	return server
}
