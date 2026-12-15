// Copyright (c) Traceforce, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"fmt"
	"os"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

const (
	// providerConfig is a shared configuration to combine with the actual
	// test configuration so the Traceforce client is properly configured.
	// The provider will use the TRACEFORCE_API_KEY environment variable for authentication.
	// To run acceptance tests, set the environment variable:
	//   export TRACEFORCE_API_KEY="your-api-key-here"
	providerConfig = `
provider "traceforce" {
  # api_key is configured via TRACEFORCE_API_KEY environment variable
}
`
)

var (
	// testAccProtoV6ProviderFactories are used to instantiate a provider during
	// acceptance testing. The factory function will be invoked for every Terraform
	// CLI command executed to create a provider server to which the CLI can
	// reattach.
	testAccProtoV6ProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
		"traceforce": providerserver.NewProtocol6WithError(New("test")()),
	}
)

// testAccPreCheck validates that the necessary environment variables are set for acceptance tests.
// This function should be called in the PreCheck field of resource.TestCase.
func testAccPreCheck(t *testing.T) {
	if v := os.Getenv("TRACEFORCE_API_KEY"); v == "" {
		t.Skip("TRACEFORCE_API_KEY environment variable must be set for acceptance tests. " +
			"Set it to run tests against the live API: export TRACEFORCE_API_KEY=\"your-api-key\"")
	}
}

// Login choice (api_key or client_id + client_secret): resolveLogin is a pure
// function, tested with a table; two end-to-end cases check that the chosen
// login reaches the API (fake_cloud_api_test.go).

func TestResolveLogin(t *testing.T) {
	set := types.StringValue
	null := types.StringNull()
	unknown := types.StringUnknown()
	cfg := func(apiKey, clientID, secret, endpoint types.String) traceforceProviderModel {
		return traceforceProviderModel{ApiKey: apiKey, ClientID: clientID, ClientSecret: secret, Endpoint: endpoint}
	}
	empty := cfg(null, null, null, null)
	for _, tc := range []struct {
		name   string
		config traceforceProviderModel
		env    map[string]string
		want   providerLogin
		errSum string // the error, or "" for none
		warn   bool   // the "Two Traceforce logins in the environment" warning
	}{
		{"api_key in the configuration", cfg(set("k"), null, null, null), nil, providerLogin{apiKey: "k"}, "", false},
		{"api_key in the configuration beats TRACEFORCE_CLIENT_ID", cfg(set("k"), null, null, null),
			map[string]string{"TRACEFORCE_CLIENT_ID": "c", "TRACEFORCE_CLIENT_SECRET": "s"}, providerLogin{apiKey: "k", clientSecret: "s"}, "", false},
		{"client_id in the configuration beats TRACEFORCE_API_KEY", cfg(null, set("c"), set("s"), null),
			map[string]string{"TRACEFORCE_API_KEY": "k"}, providerLogin{clientID: "c", clientSecret: "s"}, "", false},
		{"client login from the environment", empty,
			map[string]string{"TRACEFORCE_CLIENT_ID": "c", "TRACEFORCE_CLIENT_SECRET": "s"},
			providerLogin{clientID: "c", clientSecret: "s"}, "", false},
		{"api_key from the environment, as before", empty, map[string]string{"TRACEFORCE_API_KEY": "k"}, providerLogin{apiKey: "k"}, "", false},
		{"secret and endpoint: configuration beats environment", cfg(null, set("c"), set("s1"), set("https://a")),
			map[string]string{"TRACEFORCE_CLIENT_SECRET": "s2", "TRACEFORCE_ENDPOINT": "https://b"},
			providerLogin{clientID: "c", clientSecret: "s1", endpoint: "https://a"}, "", false},
		{"an empty configured value falls back to the environment", cfg(set(""), null, null, set("")),
			map[string]string{"TRACEFORCE_API_KEY": "k", "TRACEFORCE_ENDPOINT": "https://b"}, providerLogin{apiKey: "k", endpoint: "https://b"}, "", false},
		{"both in the configuration", cfg(set("k"), set("c"), set("s"), null), nil, providerLogin{}, "Two Traceforce logins", false},
		{"both in the environment: TRACEFORCE_API_KEY, as before (with a warning)", empty,
			map[string]string{"TRACEFORCE_API_KEY": "k", "TRACEFORCE_CLIENT_ID": "c", "TRACEFORCE_CLIENT_SECRET": "s"},
			providerLogin{apiKey: "k", clientSecret: "s"}, "", true},
		{"no login", empty, nil, providerLogin{}, "Missing Traceforce API key", false},
		{"client_id without a secret", cfg(null, set("c"), null, null), nil, providerLogin{}, "Missing Traceforce client secret", false},
		{"unknown endpoint", cfg(set("k"), null, null, unknown), nil, providerLogin{}, "Unknown Traceforce API endpoint", false},
		{"unknown api_key", cfg(unknown, null, null, null), nil, providerLogin{}, "Unknown Traceforce API key", false},
		{"unknown client_id", cfg(null, unknown, set("s"), null), nil, providerLogin{}, "Unknown Traceforce client ID", false},
		{"unknown client_secret", cfg(null, set("c"), unknown, null), nil, providerLogin{}, "Unknown Traceforce client secret", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, diags := resolveLogin(tc.config, func(k string) string { return tc.env[k] })
			if tc.errSum != "" {
				if !diags.HasError() || diags.Errors()[0].Summary() != tc.errSum {
					t.Fatalf("want error %q, got %v", tc.errSum, diags)
				}
				return
			}
			if diags.HasError() {
				t.Fatalf("unexpected error: %v", diags)
			}
			if warned := diags.WarningsCount() > 0; warned != tc.warn || diags.WarningsCount() > 1 {
				t.Fatalf("want warning=%v, got %v", tc.warn, diags)
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

const loginResource = `
resource "traceforce_cloud_connection" "test" {
  provider_name  = "aws"
  account        = "111111111111"
  module_version = "1.2.0"
}
`

func TestAccProviderLogin(t *testing.T) {
	for _, tc := range []struct {
		name     string
		env      map[string]string
		settings string
		want     string // how the fake API was called
	}{
		{"a configured api_key is sent even with TRACEFORCE_CLIENT_ID exported",
			map[string]string{"TRACEFORCE_CLIENT_ID": "client-1", "TRACEFORCE_CLIENT_SECRET": "secret-1"},
			`api_key = "` + fakeAPIKey + `"`, "api_key"},
		{"both logins in the environment use TRACEFORCE_API_KEY, as before",
			map[string]string{"TRACEFORCE_API_KEY": fakeAPIKey, "TRACEFORCE_CLIENT_ID": "client-1", "TRACEFORCE_CLIENT_SECRET": "secret-1"},
			``, "api_key"},
		{"a client login from the environment",
			map[string]string{"TRACEFORCE_CLIENT_ID": "client-1", "TRACEFORCE_CLIENT_SECRET": "secret-1"},
			``, "client"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, v := range []string{"TRACEFORCE_API_KEY", "TRACEFORCE_CLIENT_ID", "TRACEFORCE_CLIENT_SECRET"} {
				t.Setenv(v, tc.env[v])
			}
			f, endpoint := newFakeAPI(t)
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{{
					Config: fmt.Sprintf("provider \"traceforce\" {\n  endpoint = %q\n%s\n}\n", endpoint, tc.settings) + loginResource,
					Check: func(*terraform.State) error {
						if got := f.usedLogin(); got != tc.want {
							return fmt.Errorf("logged in with %s, want %s", got, tc.want)
						}
						return nil
					},
				}},
			})
		})
	}
}

// An M365 connection uses the provider's one login, as an AWS connection does.
func TestAccProviderLoginServesEveryCloud(t *testing.T) {
	f, endpoint := newFakeAPI(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{{
			Config: connectionConfig(endpoint, "m365", "00000000-0000-4000-8000-0000000000aa", "1.2.0", "Test"),
			Check: func(*terraform.State) error {
				if got := f.usedLogin(); got != "client" {
					return fmt.Errorf("logged in with %s, want client", got)
				}
				for _, login := range f.logins {
					if _, labelled := login["device_id"]; labelled {
						return fmt.Errorf("a login sent device_id: %v", login)
					}
				}
				return nil
			},
		}},
	})
}

// One provider configuration logs in once per Terraform run, whatever clouds it
// manages: a run with an AWS and a Microsoft 365 connection logs in as often as
// the same run with AWS only.
func TestAccProviderOneLoginForBothClouds(t *testing.T) {
	logins := func(config func(endpoint string) string, check resource.TestCheckFunc) int {
		f, endpoint := newFakeAPI(t)
		resource.Test(t, resource.TestCase{
			ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
			Steps:                    []resource.TestStep{{Config: config(endpoint), Check: check}},
		})
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.logins)
	}
	awsOnly := logins(func(endpoint string) string { return collectorConfig(endpoint, "1.2.0") },
		resource.TestCheckResourceAttr(conn, "provider_name", "aws"))
	both := logins(func(endpoint string) string {
		return collectorConfig(endpoint, "1.2.0") + `
resource "traceforce_cloud_connection" "tenant" {
  provider_name  = "m365"
  account        = "00000000-0000-4000-8000-0000000000aa"
  module_version = "1.2.0"
}
`
	}, resource.ComposeAggregateTestCheckFunc(
		resource.TestCheckResourceAttr(conn, "provider_name", "aws"),
		resource.TestCheckResourceAttr("traceforce_cloud_connection.tenant", "provider_name", "m365"),
		// Terraform creates both at once, so either may be registered first.
		func(s *terraform.State) error {
			aws, tenant := s.RootModule().Resources[conn], s.RootModule().Resources["traceforce_cloud_connection.tenant"]
			if aws == nil || tenant == nil || aws.Primary.ID == tenant.Primary.ID {
				return fmt.Errorf("want two connections with their own ids")
			}
			return nil
		},
	))
	if awsOnly == 0 || both != awsOnly {
		t.Fatalf("logins: %d with AWS and Microsoft 365, %d with AWS only; want the same (one per run)", both, awsOnly)
	}
}
