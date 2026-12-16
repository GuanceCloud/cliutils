// Unless explicitly stated otherwise all files in this repository are licensed
// under the MIT License.
// This product includes software developed at Guance Cloud (https://www.guance.com/).
// Copyright 2021-present Guance, Inc.

//go:build windows

package dialtesting

import "context"

// TODO.
func TracerouteIP(ip string, opt *TracerouteOption) (routes []*Route, err error) {
	return TracerouteIPContext(context.Background(), ip, opt)
}

func TracerouteIPContext(ctx context.Context, ip string, opt *TracerouteOption) (routes []*Route, err error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return []*Route{}, nil
}
