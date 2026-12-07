// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

package dialtesting

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDNSSystemEndpoint(t *testing.T) {
	port := dnsFixturePlain(t, dnsFixtureReply, true)
	task := dnsFixtureTask(t, "auto", "")
	task.DNSServer = ""
	_, err := NewTask("", task)
	require.NoError(t, err)
	require.NoError(t, task.RenderTemplateAndInit(nil))

	blocked := netip.MustParseAddrPort("127.0.0.2:53")
	active := netip.MustParseAddrPort("127.0.0.1:" + port)
	task.resolveSystemDNS = func(context.Context) ([]netip.AddrPort, error) {
		return []netip.AddrPort{netip.AddrPortFrom(blocked.Addr(), 0), active}, nil
	}
	var checked []netip.AddrPort
	task.SetSystemDNSValidator(func(_ context.Context, endpoint netip.AddrPort) error {
		checked = append(checked, endpoint)
		if endpoint == blocked {
			return errors.New("address is blocked")
		}
		return nil
	})
	fields := dnsAssertRun(t, task, true)
	tags, _ := task.GetResults()
	require.Equal(t, []netip.AddrPort{blocked, active}, checked)
	require.Equal(t, "127.0.0.1", tags["dest_ip"])
	require.Equal(t, port, tags["dest_port"])
	require.Equal(t, "system_nameserver", fields["bootstrap_source"])
	require.Empty(t, task.Port)
	require.Empty(t, task.DNSServer)
	require.Len(t, task.result.Queries[0].Attempts, 2)
	require.Equal(t, "tcp", task.result.Queries[0].Attempts[1].Transport)

	task.SetSystemDNSValidator(func(context.Context, netip.AddrPort) error { return errors.New("address is blocked") })
	fields = dnsAssertRun(t, task, false)
	require.Equal(t, "address_denied", fields["error_code"])
	tags, _ = task.GetResults()
	require.NotContains(t, tags, "dest_ip")
}

func TestDNSSystemEndpointValidation(t *testing.T) {
	for _, raw := range []string{
		"{\"external_id\":\"dns-system-test\",\"status\":\"OK\",\"frequency\":\"1m\",\"domain\":\"x.test\",\"port\":\"53\",\"success_when\":[{\"response_time\":\"1s\"}]}",
		"{\"external_id\":\"dns-system-test\",\"status\":\"OK\",\"frequency\":\"1m\",\"domain\":\"x.test\",\"server_ip\":\"127.0.0.1\",\"success_when\":[{\"response_time\":\"1s\"}]}",
		"{\"external_id\":\"dns-system-test\",\"status\":\"OK\",\"frequency\":\"1m\",\"domain\":\"x.test\",\"protocol\":\"dot\",\"success_when\":[{\"response_time\":\"1s\"}]}",
	} {
		task, err := NewTask(raw, &DNSTask{})
		require.NoError(t, err)
		require.ErrorContains(t, task.Check(), "dns_server")
	}
	raw := "{\"external_id\":\"dns-system-test\",\"status\":\"OK\",\"frequency\":\"1m\",\"domain\":\"x.test\",\"dns_server\":\"{{server}}\",\"config_vars\":[{\"name\":\"server\",\"value\":\"\"}],\"success_when\":[{\"response_time\":\"1s\"}]}"
	task, err := NewTask(raw, &DNSTask{})
	require.NoError(t, err)
	require.NoError(t, task.Check())
	require.ErrorContains(t, task.RenderTemplateAndInit(nil), "dns_server rendered")
}

func TestDNSSystemNameserversFile(t *testing.T) {
	servers, err := scanNameservers(strings.NewReader("search default.svc.cluster.local\n" +
		"nameserver 10.96.0.10 # Kubernetes\nnameserver invalid\nnameserver 2001:db8::53\n"))
	require.NoError(t, err)
	require.Equal(t, []netip.AddrPort{
		netip.MustParseAddrPort("10.96.0.10:0"),
		netip.MustParseAddrPort("[2001:db8::53]:0"),
	}, servers)
}
