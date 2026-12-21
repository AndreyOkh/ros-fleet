package zabbix

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/AndreyOkh/ros-fleet/internal/config"
)

func startMockTrapper(t *testing.T, handler func(conn net.Conn)) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		handler(conn)
	}()

	return ln.Addr().String()
}

func readZBXPacket(t *testing.T, r io.Reader) []byte {
	t.Helper()
	var hdr [zbxHeaderLen]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		t.Fatalf("read header failed: %v", err)
	}
	if !bytes.Equal(hdr[0:5], []byte(zbxHeader)) {
		t.Fatalf("invalid header: %q", hdr[0:5])
	}
	length := binary.LittleEndian.Uint64(hdr[5:13])
	body := make([]byte, length)
	if _, err := io.ReadFull(r, body); err != nil {
		t.Fatalf("read body failed: %v", err)
	}
	return body
}

func TestNormalizeServerAddr(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"  ", ""},
		{"127.0.0.1", "127.0.0.1:10051"},
		{"zabbix.local", "zabbix.local:10051"},
		{"zabbix.local:10052", "zabbix.local:10052"},
		{"::1", "[::1]:10051"},
		{"[::1]:10055", "[::1]:10055"},
	}
	for _, tc := range tests {
		if got := NormalizeServerAddr(tc.in); got != tc.want {
			t.Errorf("NormalizeServerAddr(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSenderSendPayloadAndProtocol(t *testing.T) {
	var receivedReq senderRequest
	addr := startMockTrapper(t, func(conn net.Conn) {
		body := readZBXPacket(t, conn)
		if err := json.Unmarshal(body, &receivedReq); err != nil {
			t.Errorf("unmarshal request failed: %v", err)
			return
		}
		resp := `{"response":"success","info":"processed: 1; failed: 0; total: 1; seconds spent: 0.0001"}`
		_, _ = conn.Write(EncodePacket([]byte(resp)))
	})

	sender := NewSender(config.ZabbixTrapperConfig{
		Enabled:    true,
		Server:     addr,
		Host:       "ros-fleet-test",
		ItemKey:    "rosfleet.metrics",
		TimeoutSec: 5,
	}, slog.Default())

	payload := BuildMetrics(SnapshotInput{
		Config: config.Config{
			Routers: []config.RouterConfig{{Name: "R1", Host: "10.0.0.1"}},
		},
		Now: time.Unix(1700000000, 0),
	})

	resp, err := sender.SendPayload(context.Background(), payload)
	if err != nil {
		t.Fatalf("SendPayload failed: %v", err)
	}
	if resp.Response != "success" || !strings.Contains(resp.Info, "processed: 1") {
		t.Errorf("unexpected response: %+v", resp)
	}

	if receivedReq.Request != "sender data" {
		t.Errorf("request = %q, want %q", receivedReq.Request, "sender data")
	}
	if len(receivedReq.Data) != 1 {
		t.Fatalf("len(data) = %d, want 1", len(receivedReq.Data))
	}
	item := receivedReq.Data[0]
	if item.Host != "ros-fleet-test" || item.Key != "rosfleet.metrics" || item.Clock != 1700000000 {
		t.Errorf("unexpected item metadata: %+v", item)
	}

	var decoded MetricsPayload
	if err := json.Unmarshal([]byte(item.Value), &decoded); err != nil {
		t.Fatalf("item value is not valid MetricsPayload JSON: %v", err)
	}
	if len(decoded.Routers) != 1 || decoded.Routers[0].Name != "R1" {
		t.Errorf("unexpected decoded routers: %+v", decoded.Routers)
	}
}

func TestSenderErrors(t *testing.T) {
	t.Run("disabled", func(t *testing.T) {
		s := NewSender(config.ZabbixTrapperConfig{Enabled: false}, nil)
		if _, err := s.Send(context.Background(), []TrapperItem{{Host: "h", Key: "k", Value: "v"}}); err == nil {
			t.Fatal("expected error when disabled")
		}
	})

	t.Run("server rejects payload", func(t *testing.T) {
		addr := startMockTrapper(t, func(conn net.Conn) {
			_ = readZBXPacket(t, conn)
			_, _ = conn.Write(EncodePacket([]byte(`{"response":"failed","info":"bad data"}`)))
		})
		s := NewSender(config.ZabbixTrapperConfig{Enabled: true, Server: addr, TimeoutSec: 3}, nil)
		_, err := s.Send(context.Background(), []TrapperItem{{Host: "h", Key: "k", Value: "v"}})
		if err == nil || !strings.Contains(err.Error(), "rejected payload") {
			t.Errorf("expected rejected payload error, got %v", err)
		}
	})

	t.Run("invalid response header", func(t *testing.T) {
		addr := startMockTrapper(t, func(conn net.Conn) {
			_ = readZBXPacket(t, conn)
			_, _ = conn.Write([]byte("NOT_ZBXD_123456789"))
		})
		s := NewSender(config.ZabbixTrapperConfig{Enabled: true, Server: addr, TimeoutSec: 3}, nil)
		_, err := s.Send(context.Background(), []TrapperItem{{Host: "h", Key: "k", Value: "v"}})
		if err == nil || !strings.Contains(err.Error(), "invalid zabbix trapper protocol header") {
			t.Errorf("expected invalid header error, got %v", err)
		}
	})

	t.Run("read timeout", func(t *testing.T) {
		addr := startMockTrapper(t, func(conn net.Conn) {
			_ = readZBXPacket(t, conn)
			time.Sleep(1500 * time.Millisecond)
		})
		s := NewSender(config.ZabbixTrapperConfig{Enabled: true, Server: addr, TimeoutSec: 1}, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		if _, err := s.Send(ctx, []TrapperItem{{Host: "h", Key: "k", Value: "v"}}); err == nil {
			t.Fatal("expected timeout error")
		}
	})
}
