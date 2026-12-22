package main

import (
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"
)

// Enter the two-buffer path, then let the test control when the sink drains.
// net.Pipe synchronizes each write with a read and never uses a network socket.
func bulkPipe(t *testing.T) (client, source, peer net.Conn, done <-chan struct{}) {
	t.Helper()
	client, source = net.Pipe()
	target, peer := net.Pipe()
	t.Cleanup(func() { client.Close(); source.Close(); peer.Close() })
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		defer target.Close()
		forwardStream(target, source, source, time.Minute)
	}()
	if _, err := client.Write(make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(peer, make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	return client, source, peer, stopped
}

func TestBulkTunnelDrainsPendingBytesAfterBackpressure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _, peer, done := bulkPipe(t)
		// The pending tail is readable as soon as either buffer becomes free.
		for _, part := range []string{"first", "second"} {
			if _, err := io.WriteString(client, part); err != nil {
				t.Fatal(err)
			}
		}
		sent := make(chan error, 1)
		go func() {
			_, err := io.WriteString(client, "tail")
			sent <- err
			client.Close()
		}()
		synctest.Wait()
		time.Sleep(2 * time.Minute)
		got, err := io.ReadAll(peer)
		if err != nil || string(got) != "firstsecondtail" {
			t.Fatalf("after backpressure: %q, %v", got, err)
		}
		if err := <-sent; err != nil {
			t.Fatal(err)
		}
		<-done
	})
}

func TestBulkTunnelWaitsForSinkBeforeTimingOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _, peer, done := bulkPipe(t)
		block := make([]byte, 128<<10)
		if _, err := client.Write(block); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		if _, err := io.ReadFull(peer, block); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("write stall consumed the next read's idle period")
		default:
		}
		if _, err := io.WriteString(client, "next"); err != nil {
			t.Fatal(err)
		}
		got := make([]byte, 4)
		if _, err := io.ReadFull(peer, got); err != nil || string(got) != "next" {
			t.Fatal(string(got), err)
		}
		synctest.Wait()
		start := time.Now()
		<-done
		if elapsed := time.Since(start); elapsed != time.Minute {
			t.Fatal("idle period", elapsed)
		}
	})
}

func TestBulkTunnelFailedWriteInterruptsStalledDrain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, source, peer, done := bulkPipe(t)
		if _, err := io.WriteString(client, "blocked"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		peer.Close()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("reader outlived failed write")
		}
		go func() { io.WriteString(source, "response") }()
		got := make([]byte, 8)
		if _, err := io.ReadFull(client, got); err != nil || string(got) != "response" {
			t.Fatal(string(got), err)
		}
	})
}

func TestBulkTunnelGetsItsFullReadTimeoutAfterAWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _, peer, done := bulkPipe(t)
		if _, err := io.WriteString(client, "wait"); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		time.Sleep(55 * time.Second)
		data := make([]byte, 4)
		if _, err := io.ReadFull(peer, data); err != nil || string(data) != "wait" {
			t.Fatal(string(data), err)
		}
		synctest.Wait()
		start := time.Now()
		<-done
		if elapsed := time.Since(start); elapsed != time.Minute {
			t.Fatal("idle period after backpressure", elapsed)
		}
	})
}
