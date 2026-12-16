// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"context"
	"math"
	"net"
	"reflect"
	"runtime"
	"time"
)

const (
	MaxTimeout = 10 * time.Second
	MaxHops    = 60
	MaxRetry   = 3
)

var (
	lookupIP        = net.LookupIP
	runTracerouteIP = TracerouteIP

	defaultLookupIPPtr        = reflect.ValueOf(net.LookupIP).Pointer()
	defaultRunTracerouteIPPtr = reflect.ValueOf(TracerouteIP).Pointer()
)

func lookupIPContext(ctx context.Context, host string) ([]net.IP, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if reflect.ValueOf(lookupIP).Pointer() != defaultLookupIPPtr {
		return lookupIP(host)
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	ips := make([]net.IP, 0, len(addrs))
	for _, addr := range addrs {
		ips = append(ips, addr.IP)
	}
	return ips, nil
}

func runTracerouteIPContext(ctx context.Context, ip string, opt *TracerouteOption) ([]*Route, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if reflect.ValueOf(runTracerouteIP).Pointer() != defaultRunTracerouteIPPtr {
		return runTracerouteIP(ip, opt)
	}
	return TracerouteIPContext(ctx, ip, opt)
}

// TracerouteOption represent traceroute option.
type TracerouteOption struct {
	Hops    int
	Retry   int
	Timeout string

	timeout time.Duration
}

// Response for sent packet, may be failed response when timeout.
type Response struct {
	From         net.IP
	ResponseTime time.Duration

	fail bool
}

// RouteItem  represent each retry response.
type RouteItem struct {
	IP           string  `json:"ip"`
	ResponseTime float64 `json:"response_time"`
}

// Route is summary for each hop.
type Route struct {
	Total   int          `json:"total"`
	Failed  int          `json:"failed"`
	Loss    float64      `json:"loss"`
	AvgCost float64      `json:"avg_cost"`
	MinCost float64      `json:"min_cost"`
	MaxCost float64      `json:"max_cost"`
	StdCost float64      `json:"std_cost"`
	Items   []*RouteItem `json:"items"`
}

// Packet represent sent packet.
type Packet struct {
	ID  int
	Dst net.IP

	startTime time.Time
}

func preferredIP(ips []net.IP) net.IP {
	for _, ip := range ips {
		if ip.To4() != nil {
			return ip
		}
	}

	if len(ips) == 0 {
		return nil
	}

	return ips[0]
}

func mean(v []float64) float64 {
	var res float64 = 0
	var n int = len(v)

	if n == 0 {
		return 0
	}

	for i := 0; i < n; i++ {
		res += v[i]
	}
	return res / float64(n)
}

func variance(v []float64) float64 {
	var res float64 = 0
	m := mean(v)
	var n int = len(v)
	for i := 0; i < n; i++ {
		res += (v[i] - m) * (v[i] - m)
	}
	if n <= 1 {
		return 0
	}
	return res / float64(n-1)
}

func std(v []float64) float64 {
	if len(v) == 0 {
		return 0
	}
	return math.Sqrt(variance(v))
}

// IsEnabledTraceroute return true when traceroute enabled and not windows.
func IsEnabledTraceroute(enabled bool) bool {
	if runtime.GOOS == "windows" {
		return false
	}

	return enabled
}
