package zabbix

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"strings"
	"time"

	"github.com/AndreyOkh/ros-fleet/internal/config"
)

const (
	zbxHeader          = "ZBXD\x01"
	zbxHeaderLen       = 5 + 8 // "ZBXD\x01" + uint64 little-endian payload length
	defaultTrapperPort = "10051"
	defaultItemKey     = "rosfleet.metrics"
	defaultTimeoutSec  = 10
	maxResponseSize    = 16 * 1024 * 1024
)

// TrapperItem represents a single metric entry in the Zabbix sender protocol.
type TrapperItem struct {
	Host  string `json:"host"`
	Key   string `json:"key"`
	Value string `json:"value"`
	Clock int64  `json:"clock,omitempty"`
}

type senderRequest struct {
	Request string        `json:"request"`
	Data    []TrapperItem `json:"data"`
	Clock   int64         `json:"clock,omitempty"`
}

// SenderResponse represents the JSON response returned by Zabbix server/proxy trapper.
type SenderResponse struct {
	Response string `json:"response"`
	Info     string `json:"info"`
}

// Sender pushes metrics to Zabbix Server/Proxy using the native ZBXD\x01 TCP protocol.
type Sender struct {
	cfg    config.ZabbixTrapperConfig
	logger *slog.Logger
}

// NewSender creates a new Zabbix trapper Sender client.
func NewSender(cfg config.ZabbixTrapperConfig, logger *slog.Logger) *Sender {
	if logger == nil {
		logger = slog.Default()
	}
	return &Sender{
		cfg:    cfg,
		logger: logger.With(slog.String("component", "zabbix_sender")),
	}
}

// NormalizeServerAddr trims whitespace and appends default port 10051 when missing.
func NormalizeServerAddr(server string) string {
	addr := strings.TrimSpace(server)
	if addr == "" {
		return ""
	}
	if _, _, err := net.SplitHostPort(addr); err != nil {
		return net.JoinHostPort(addr, defaultTrapperPort)
	}
	return addr
}

// EncodePacket wraps a JSON payload in the Zabbix sender binary frame (ZBXD\x01 + uint64 LE length + payload).
func EncodePacket(payload []byte) []byte {
	pkt := make([]byte, zbxHeaderLen+len(payload))
	copy(pkt[0:5], zbxHeader)
	binary.LittleEndian.PutUint64(pkt[5:13], uint64(len(payload)))
	copy(pkt[13:], payload)
	return pkt
}

// Send transmits one or more TrapperItem entries to the configured Zabbix server/proxy.
func (s *Sender) Send(ctx context.Context, items []TrapperItem) (*SenderResponse, error) {
	if !s.cfg.Enabled {
		return nil, errors.New("zabbix trapper sender is disabled")
	}

	addr := NormalizeServerAddr(s.cfg.Server)
	if addr == "" {
		return nil, errors.New("zabbix trapper server address is empty")
	}

	if len(items) == 0 {
		return nil, errors.New("no zabbix trapper items to send")
	}

	timeoutSec := s.cfg.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = defaultTimeoutSec
	}
	timeout := time.Duration(timeoutSec) * time.Second

	reqPayload := senderRequest{
		Request: "sender data",
		Data:    items,
		Clock:   time.Now().Unix(),
	}
	reqBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal zabbix sender request: %w", err)
	}

	dialer := net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to zabbix trapper %s: %w", addr, err)
	}
	defer conn.Close()

	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	if err := conn.SetDeadline(deadline); err != nil {
		return nil, fmt.Errorf("failed to set connection deadline: %w", err)
	}

	packet := EncodePacket(reqBytes)
	if _, err := conn.Write(packet); err != nil {
		return nil, fmt.Errorf("failed to send packet to zabbix trapper %s: %w", addr, err)
	}

	var hdr [zbxHeaderLen]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return nil, fmt.Errorf("failed to read zabbix trapper response header: %w", err)
	}
	if !bytes.Equal(hdr[0:5], []byte(zbxHeader)) {
		return nil, fmt.Errorf("invalid zabbix trapper protocol header: %q", hdr[0:5])
	}

	respLen := binary.LittleEndian.Uint64(hdr[5:13])
	if respLen == 0 || respLen > maxResponseSize {
		return nil, fmt.Errorf("invalid zabbix trapper response length: %d", respLen)
	}

	respBody := make([]byte, respLen)
	if _, err := io.ReadFull(conn, respBody); err != nil {
		return nil, fmt.Errorf("failed to read zabbix trapper response body: %w", err)
	}

	var resp SenderResponse
	if err := json.Unmarshal(respBody, &resp); err != nil {
		return nil, fmt.Errorf("failed to parse zabbix trapper response JSON: %w", err)
	}
	if resp.Response != "success" {
		return &resp, fmt.Errorf("zabbix trapper rejected payload: response=%q info=%q", resp.Response, resp.Info)
	}

	s.logger.Info("Pushed metrics to Zabbix trapper",
		slog.String("server", addr),
		slog.Int("items", len(items)),
		slog.String("info", resp.Info),
	)
	return &resp, nil
}

// SendPayload marshals MetricsPayload and pushes it as a single master trapper item.
func (s *Sender) SendPayload(ctx context.Context, payload MetricsPayload) (*SenderResponse, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal zabbix metrics payload: %w", err)
	}

	itemKey := strings.TrimSpace(s.cfg.ItemKey)
	if itemKey == "" {
		itemKey = defaultItemKey
	}

	return s.Send(ctx, []TrapperItem{
		{
			Host:  strings.TrimSpace(s.cfg.Host),
			Key:   itemKey,
			Value: string(data),
			Clock: payload.GeneratedAt,
		},
	})
}
