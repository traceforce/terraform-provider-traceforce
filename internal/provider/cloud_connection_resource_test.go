// Copyright (c) Traceforce, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	fwresource "github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	traceforce "github.com/traceforce/traceforce-go-sdk"
)

// These tests run against the fake Traceforce API (fake_cloud_api_test.go).

func TestAccCloudConnectionLifecycle(t *testing.T) {
	f, endpoint := newFakeAPI(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: collectorConfig(endpoint, "1.2.0"),
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(conn, "id", fakeConnID),
					resource.TestCheckResourceAttr(conn, "status", "pending"),
					resource.TestCheckResourceAttr(conn, "name", "Test"),
					resource.TestCheckNoResourceAttr(conn, "module_commit"),
					f.expect(func() error {
						// One login per Terraform operation, with the API client and no device id.
						for _, login := range f.logins {
							if _, labelled := login["device_id"]; labelled || login["client_id"] != "client-1" || login["client_secret"] != "secret-1" {
								return fmt.Errorf("a login sent %v", login)
							}
						}
						return nil
					}),
				),
			},
			{
				// Import by id fills every attribute from Traceforce, the cloud included.
				ResourceName:      conn,
				ImportState:       true,
				ImportStateId:     fakeConnID,
				ImportStateVerify: true,
			},
			{
				// The older <cloud>/<id> form still imports.
				ResourceName:      conn,
				ImportState:       true,
				ImportStateId:     "aws/" + fakeConnID,
				ImportStateVerify: true,
			},
			{
				// Its cloud is ignored: the connection's own (aws) is read from Traceforce.
				ResourceName:      conn,
				ImportState:       true,
				ImportStateId:     "m365/" + fakeConnID,
				ImportStateVerify: true,
			},
			{
				// An id Traceforce does not have is refused, not imported empty.
				ResourceName:  conn,
				ImportState:   true,
				ImportStateId: otherConnID,
				ExpectError:   regexp.MustCompile(`Cannot import non-existent remote object`),
			},
			{
				// Anything else with a slash is not an id, refused before any call.
				ResourceName:  conn,
				ImportState:   true,
				ImportStateId: "gcp/" + fakeConnID,
				ExpectError:   regexp.MustCompile(`Invalid import ID`),
			},
			{
				// New bundle: registered again, same connection (no replace).
				Config: collectorConfig(endpoint, "1.3.0"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(conn, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(conn, "id", fakeConnID),
					resource.TestCheckResourceAttr(conn, "module_version", "1.3.0"),
				),
			},
			{
				// Status from Traceforce is refreshed.
				PreConfig: func() { f.set("status", "connected") },
				Config:    collectorConfig(endpoint, "1.3.0"),
				Check:     resource.TestCheckResourceAttr(conn, "status", "connected"),
			},
		},
		// Destroy: the connection is disconnected once.
		CheckDestroy: f.expect(func() error {
			if f.deletes != 1 {
				return fmt.Errorf("expected 1 DELETE, got %d", f.deletes)
			}
			return nil
		}),
	})
}

func TestAccCloudConnectionGoneIsRecreated(t *testing.T) {
	f, endpoint := newFakeAPI(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: collectorConfig(endpoint, "1.2.0")},
			{
				// Disconnected in Settings: GET answers 404, so the next apply registers it again.
				PreConfig: func() { f.mu.Lock(); f.row = nil; f.mu.Unlock() },
				Config:    collectorConfig(endpoint, "1.2.0"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(conn, plancheck.ResourceActionCreate),
				}},
				Check: resource.TestCheckResourceAttr(conn, "id", fakeConnID),
			},
		},
	})
}

func TestAccCloudConnectionDriftIsDetected(t *testing.T) {
	f, endpoint := newFakeAPI(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: collectorConfig(endpoint, "1.2.0")},
			{
				// Another workspace registered a different bundle: the plan registers ours again.
				PreConfig:          func() { f.set("module_version", "1.9.0") },
				Config:             collectorConfig(endpoint, "1.2.0"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
			{
				// module_commit set in Traceforce but not in the configuration: cleared on the next apply.
				PreConfig:          func() { f.set("module_version", "1.2.0"); f.set("module_commit", "abc") },
				Config:             collectorConfig(endpoint, "1.2.0"),
				PlanOnly:           true,
				ExpectNonEmptyPlan: true,
			},
		},
	})
}

func TestAccCloudConnectionImportedUppercaseAccount(t *testing.T) {
	f, endpoint := newFakeAPI(t)
	upper := "AAAAAAAA-0000-4000-8000-00000000000A"
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				// A connection that exists in Traceforce (lowercase), not yet in any state.
				PreConfig: func() {
					f.mu.Lock()
					f.row = map[string]any{"id": fakeConnID, "provider": "m365", "account": strings.ToLower(upper), "status": "connected",
						"name": "Test", "module_version": "1.2.0", "module_commit": nil, "regions": []string{}}
					f.mu.Unlock()
				},
				Config:             connectionConfig(endpoint, "m365", upper, "1.2.0", "Test"),
				ResourceName:       conn,
				ImportState:        true,
				ImportStateId:      fakeConnID,
				ImportStatePersist: true,
			},
			{
				// The configuration's uppercase tenant after the import: updated in place, not replaced.
				Config: connectionConfig(endpoint, "m365", upper, "1.2.0", "Test"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(conn, plancheck.ResourceActionUpdate),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(conn, "id", fakeConnID),
					resource.TestCheckResourceAttr(conn, "account", upper),
					f.expect(func() error { return expectEqual(f.deletes, 0) }),
				),
			},
		},
	})
}

func TestAccCloudConnectionAccountCase(t *testing.T) {
	f, endpoint := newFakeAPI(t)
	upper := "AAAAAAAA-0000-4000-8000-00000000000A" // Traceforce stores it in lowercase
	lower := "aaaaaaaa-0000-4000-8000-00000000000a"
	noDisconnect := f.expect(func() error {
		if f.deletes != 0 {
			return fmt.Errorf("the connection was disconnected %d time(s)", f.deletes)
		}
		return nil
	})
	inPlace := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
		plancheck.ExpectResourceAction(conn, plancheck.ResourceActionUpdate),
	}}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{
				Config: connectionConfig(endpoint, "m365", upper, "1.2.0", "Test"),
				Check:  resource.TestCheckResourceAttr(conn, "account", upper),
			},
			{Config: connectionConfig(endpoint, "m365", upper, "1.2.0", "Test"), PlanOnly: true}, // nothing to do
			{
				// A case-only edit of the configuration: also in place.
				Config:           connectionConfig(endpoint, "m365", lower, "1.2.0", "Test"),
				ConfigPlanChecks: inPlace,
				Check:            resource.ComposeAggregateTestCheckFunc(resource.TestCheckResourceAttr(conn, "id", fakeConnID), noDisconnect),
			},
			{
				// Another account: replaced.
				Config: connectionConfig(endpoint, "m365", "bbbbbbbb-0000-4000-8000-00000000000b", "1.2.0", "Test"),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(conn, plancheck.ResourceActionDestroyBeforeCreate),
				}},
			},
		},
	})
}

func TestAccCloudConnectionNameRemoved(t *testing.T) {
	f, endpoint := newFakeAPI(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: collectorConfig(endpoint, "1.2.0")},
			{
				// The collector's upload replaced the name; then name is removed and the bundle changes.
				PreConfig: func() { f.set("name", "collector-name") },
				Config:    connectionConfig(endpoint, "aws", "111111111111", "1.3.0", ""),
				Check: f.expect(func() error {
					last := f.posts[len(f.posts)-1]
					if _, sent := last["name"]; sent {
						return fmt.Errorf("a removed name was sent again: %v", last)
					}
					return expectEqual(f.row["name"], "collector-name")
				}),
			},
			{
				// Set again: sent.
				Config: connectionConfig(endpoint, "aws", "111111111111", "1.3.0", "Prod"),
				Check:  f.expect(func() error { return expectEqual(f.row["name"], "Prod") }),
			},
		},
	})
}

func TestAccCloudConnectionAlreadyRegistered(t *testing.T) {
	f, endpoint := newFakeAPI(t)
	f.existing = true // e.g. connected by an earlier collector: taken over (with the takenOver warning)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: collectorConfig(endpoint, "1.2.0"), Check: resource.TestCheckResourceAttr(conn, "id", fakeConnID)},
		},
	})
}

// Create is called directly (the test framework does not show warnings), against
// the fake API: only an account registered before (created: false) warns.
func TestCreateWarnsOnlyForAnExistingConnection(t *testing.T) {
	for _, existing := range []bool{true, false} {
		t.Run(fmt.Sprintf("existing=%v", existing), func(t *testing.T) {
			ctx := t.Context()
			f, endpoint := newFakeAPI(t)
			f.existing = existing
			client, err := traceforce.NewClient(fakeAPIKey, endpoint, nil)
			if err != nil {
				t.Fatal(err)
			}
			r := &cloudConnectionResource{client: client}
			var s fwresource.SchemaResponse
			r.Schema(ctx, fwresource.SchemaRequest{}, &s)
			plan := tfsdk.Plan{Schema: s.Schema}
			if diags := plan.Set(ctx, &cloudConnectionResourceModel{
				ID: types.StringUnknown(), ProviderName: types.StringValue("aws"), Account: types.StringValue("111111111111"),
				Name: types.StringValue("Test"), ModuleVersion: types.StringValue("1.2.0"), ModuleCommit: types.StringNull(),
				Status: types.StringUnknown(),
			}); diags.HasError() {
				t.Fatal(diags)
			}
			resp := fwresource.CreateResponse{State: tfsdk.State{Schema: s.Schema}}
			r.Create(ctx, fwresource.CreateRequest{Plan: plan, Config: tfsdk.Config{Schema: s.Schema, Raw: plan.Raw}}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatal(resp.Diagnostics)
			}
			warned := resp.Diagnostics.WarningsCount() == 1 && resp.Diagnostics.Warnings()[0].Summary() == "Cloud connection already registered"
			if warned != existing || resp.Diagnostics.WarningsCount() > 1 {
				t.Fatalf("existing=%v: want the takeover warning only for an existing connection, got %v", existing, resp.Diagnostics)
			}
		})
	}
}

func TestRegisterFailedMessages(t *testing.T) {
	var tooOld, other diag.Diagnostics
	registerFailed(&tooOld, "1.0.0", &traceforce.APIError{StatusCode: 426, Code: traceforce.CodeCollectorTooOld})
	registerFailed(&other, "1.0.0", errors.New("HTTP 500: boom"))
	if tooOld.Errors()[0].Summary() != "Collector bundle too old" || other.Errors()[0].Summary() != "Error registering cloud connection" {
		t.Fatalf("got %v / %v", tooOld, other)
	}
}

func TestAccCloudConnectionOldBundle(t *testing.T) {
	f, endpoint := newFakeAPI(t)
	f.tooOld = true
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: collectorConfig(endpoint, "1.0.0"), ExpectError: regexp.MustCompile(`Collector bundle too old`)},
		},
	})
}

func TestAccCloudConnectionOldBundleOnUpdate(t *testing.T) {
	f, endpoint := newFakeAPI(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: collectorConfig(endpoint, "1.2.0")},
			{
				PreConfig:   func() { f.mu.Lock(); f.tooOld = true; f.mu.Unlock() },
				Config:      collectorConfig(endpoint, "1.0.0"),
				ExpectError: regexp.MustCompile(`Collector bundle too old`),
			},
		},
	})
}

func TestAccCloudConnectionUnknownCloud(t *testing.T) {
	f, endpoint := newFakeAPI(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: connectionConfig(endpoint, "gcp", "p", "1.2.0", "Test"), ExpectError: regexp.MustCompile(`provider_name must be one of aws, m365`)},
		},
	})
	if len(f.posts) != 0 {
		t.Fatalf("nothing should be sent, got %d registrations", len(f.posts))
	}
}

func expectEqual(got, want any) error {
	if got != want {
		return fmt.Errorf("got %v, want %v", got, want)
	}
	return nil
}

func TestAccCloudConnectionNameIsNotRefreshed(t *testing.T) {
	f, endpoint := newFakeAPI(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
		Steps: []resource.TestStep{
			{Config: collectorConfig(endpoint, "1.2.0")},
			{
				// The collector's upload renamed the connection: not a change for this configuration.
				PreConfig: func() { f.set("name", "collector-name") },
				Config:    collectorConfig(endpoint, "1.2.0"),
				PlanOnly:  true,
			},
		},
	})
}

// An empty account, module_version, module_commit or name is refused at plan, before anything is sent.
func TestAccCloudConnectionEmptyValue(t *testing.T) {
	for _, attr := range []string{"account", "module_version", "module_commit", "name"} {
		t.Run(attr, func(t *testing.T) {
			f, endpoint := newFakeAPI(t)
			values := map[string]string{"account": "111111111111", "module_version": "1.2.0", attr: ""}
			body := ""
			for _, k := range []string{"account", "module_version", "module_commit", "name"} {
				if v, ok := values[k]; ok {
					body += fmt.Sprintf("  %s = %q\n", k, v)
				}
			}
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: testAccProtoV6ProviderFactories,
				Steps: []resource.TestStep{
					{
						Config: collectorProvider(endpoint) + fmt.Sprintf(`
resource "traceforce_cloud_connection" "test" {
  provider_name = "aws"
%s}
`, body),
						ExpectError: regexp.MustCompile(`Empty ` + attr),
					},
				},
			})
			if len(f.posts) != 0 {
				t.Fatalf("nothing should be sent, got %d registrations", len(f.posts))
			}
		})
	}
}
