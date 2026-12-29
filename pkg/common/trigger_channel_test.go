package common

import (
	"context"
	"testing"
	"time"
)

type panickyWorker struct {
	ch   chan Cmd2Value
	done chan string
}

func (w *panickyWorker) GetCh() chan Cmd2Value { return w.ch }

func (w *panickyWorker) Work(cmd Cmd2Value) {
	if cmd.Cmd == "panic" {
		panic("broken message")
	}
	w.done <- cmd.Cmd
}

func TestDoListener_PanicDoesNotStopLaterCommands(t *testing.T) {
	w := &panickyWorker{ch: make(chan Cmd2Value, 2), done: make(chan string, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { defer close(stopped); DoListener(ctx, w) }()
	w.ch <- Cmd2Value{Cmd: "panic", Ctx: ctx}
	w.ch <- Cmd2Value{Cmd: "next", Ctx: ctx}
	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
		t.Error("the command after the panic was not handled")
	}
	cancel()
	<-stopped
}
