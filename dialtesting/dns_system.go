// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strconv"
	"strings"
)

func (t *DNSTask) endpointHost() string {
	if t.UsesSystemDNS() {
		return t.result.IP
	}
	return t.host
}

func (t *DNSTask) endpointPort() string {
	if t.result.Port != "" {
		return t.result.Port
	}
	return t.Port
}

func (t *DNSTask) selectSystemDNS(
	ctx context.Context,
	validateIP func(context.Context, net.IP) error,
	validateEndpoint func(context.Context, netip.AddrPort) error,
) error {
	t.result.BootstrapSource = "system_nameserver"
	resolve := t.resolveSystemDNS
	if resolve == nil {
		resolve = systemDNSEndpoints
	}
	candidates, err := resolve(ctx)
	if err != nil {
		return err
	}

	var denied error
	for _, endpoint := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !endpoint.IsValid() || endpoint.Addr().IsUnspecified() {
			continue
		}
		if endpoint.Port() == 0 {
			endpoint = netip.AddrPortFrom(endpoint.Addr(), 53)
		}
		switch {
		case validateEndpoint != nil:
			denied = validateEndpoint(ctx, endpoint)
		case validateIP != nil:
			denied = validateIP(ctx, endpoint.Addr().AsSlice())
		}
		if denied != nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		t.result.IP = endpoint.Addr().String()
		t.result.Port = strconv.Itoa(int(endpoint.Port()))
		return nil
	}
	if denied != nil {
		t.result.Code = "address_denied"
		return denied
	}
	return errors.New("node DNS has no usable addresses")
}

func systemDNSEndpoints(ctx context.Context) ([]netip.AddrPort, error) {
	if runtime.GOOS != "linux" {
		return nil, errors.New("node DNS discovery requires Linux")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f, err := os.Open("/etc/resolv.conf")
	if err != nil {
		return nil, fmt.Errorf("read node DNS configuration: %w", err)
	}
	defer f.Close()
	return scanNameservers(f)
}

func scanNameservers(r io.Reader) ([]netip.AddrPort, error) {
	var addresses []netip.AddrPort
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		if comment := strings.IndexAny(line, "#;"); comment >= 0 {
			line = line[:comment]
		}
		fields := strings.Fields(line)
		if len(fields) != 2 || fields[0] != "nameserver" {
			continue
		}
		if addr, err := netip.ParseAddr(fields[1]); err == nil {
			addresses = append(addresses, netip.AddrPortFrom(addr.Unmap(), 0))
		}
	}
	return addresses, scanner.Err()
}
