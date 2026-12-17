package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"syscall"

	"example.local/whatsapp-mcp/internal/alerts"
	"example.local/whatsapp-mcp/internal/monitor"
)

func main() {
	if len(os.Args) != 2 {
		log.Fatal("expected check or events")
	}
	var err error
	switch os.Args[1] {
	case "check":
		err = monitor.RunCheck()
	case "events":
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		defer stop()
		err = alerts.Run(ctx)
	default:
		log.Fatal("unknown mode")
	}
	if err != nil {
		log.Fatalf("monitor error (%T)", err)
	}
}
