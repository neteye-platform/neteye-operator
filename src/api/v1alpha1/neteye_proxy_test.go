// SPDX-FileCopyrightText: 2026 Würth IT Italy S.r.l.
// SPDX-License-Identifier: Apache-2.0 OR MIT

package v1alpha1

import (
	"context"
	"reflect"
	"testing"
)

func TestNetEyeValidatorValidatesProxy(t *testing.T) {
	valid := func() *NetEyeProxySpec {
		return &NetEyeProxySpec{HTTPProxy: "http://proxy.example.com:3128", HTTPSProxy: "http://proxy.example.com:3128", NoProxy: []string{".example.com", "10.0.0.0/8"}, Addresses: []string{"192.0.2.10"}}
	}
	tests := []struct {
		name    string
		mutate  func(*NetEyeProxySpec)
		wantErr bool
	}{
		{name: "valid"},
		{name: "only https proxy", mutate: func(p *NetEyeProxySpec) { p.HTTPProxy = "" }},
		{name: "CIDR address", mutate: func(p *NetEyeProxySpec) { p.Addresses = []string{"192.0.2.0/28", "2001:db8::1"} }},
		{name: "credentials Secret", mutate: func(p *NetEyeProxySpec) { p.CredentialsSecretName = "proxy-credentials" }},
		{name: "no URL", mutate: func(p *NetEyeProxySpec) { p.HTTPProxy, p.HTTPSProxy = "", "" }, wantErr: true},
		{name: "no scheme", mutate: func(p *NetEyeProxySpec) { p.HTTPProxy = "proxy.example.com:3128" }, wantErr: true},
		{name: "socks scheme", mutate: func(p *NetEyeProxySpec) { p.HTTPSProxy = "socks5://proxy.example.com:1080" }, wantErr: true},
		{name: "credentials in URL", mutate: func(p *NetEyeProxySpec) { p.HTTPProxy = "http://user:secret@proxy.example.com:3128" }, wantErr: true},
		{name: "path in URL", mutate: func(p *NetEyeProxySpec) { p.HTTPProxy = "http://proxy.example.com:3128/path" }, wantErr: true},
		{name: "invalid port", mutate: func(p *NetEyeProxySpec) { p.HTTPProxy = "http://proxy.example.com:99999" }, wantErr: true},
		{name: "no addresses", mutate: func(p *NetEyeProxySpec) { p.Addresses = nil }, wantErr: true},
		{name: "hostname address", mutate: func(p *NetEyeProxySpec) { p.Addresses = []string{"proxy.example.com"} }, wantErr: true},
		{name: "noProxy with a comma", mutate: func(p *NetEyeProxySpec) { p.NoProxy = []string{"a.example.com,b.example.com"} }, wantErr: true},
		{name: "empty noProxy entry", mutate: func(p *NetEyeProxySpec) { p.NoProxy = []string{""} }, wantErr: true},
		{name: "invalid credentials Secret", mutate: func(p *NetEyeProxySpec) { p.CredentialsSecretName = "Proxy_Credentials" }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ne := netEyeWithVersion(CurrentNetEyeVersion)
			ne.Spec.Proxy = valid()
			if tt.mutate != nil {
				tt.mutate(ne.Spec.Proxy)
			}
			_, err := (&NetEyeValidator{}).ValidateCreate(context.Background(), ne)
			if (err != nil) != tt.wantErr {
				t.Fatalf("ValidateCreate() error = %v, wantErr %t", err, tt.wantErr)
			}
		})
	}
}

func TestNetEyeProxySpecPorts(t *testing.T) {
	tests := []struct {
		name string
		spec NetEyeProxySpec
		want []int64
	}{
		{name: "one port", spec: NetEyeProxySpec{HTTPProxy: "http://proxy:3128", HTTPSProxy: "http://proxy:3128"}, want: []int64{3128}},
		{name: "scheme defaults", spec: NetEyeProxySpec{HTTPProxy: "http://proxy", HTTPSProxy: "https://proxy"}, want: []int64{80, 443}},
		{name: "sorted", spec: NetEyeProxySpec{HTTPProxy: "http://proxy:8080", HTTPSProxy: "http://proxy:3128"}, want: []int64{3128, 8080}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.spec.Ports(); !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("Ports() = %v, want %v", got, tt.want)
			}
		})
	}
}
