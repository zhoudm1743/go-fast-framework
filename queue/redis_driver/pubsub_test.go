package redis_driver

import (
	"net"
	"strconv"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/zhoudm1743/go-fast-framework/contracts"
	"github.com/zhoudm1743/go-fast-framework/mock"
	"github.com/zhoudm1743/go-fast-framework/queue/internal/driverkit"
)

func TestRedisPubSubConformance(t *testing.T) {
	driverkit.RunPubSubConformance(t, func(t *testing.T) contracts.Queue {
		srv := miniredis.RunT(t)
		host, portStr, _ := net.SplitHostPort(srv.Addr())
		port, _ := strconv.Atoi(portStr)
		d, err := New(mock.NewMockLog(), Config{Host: host, Port: port, Prefix: "ps_test"})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(d.Stop)
		return d
	})
}
