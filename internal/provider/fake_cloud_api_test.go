// Copyright (c) Traceforce, Inc.
// SPDX-License-Identifier: MPL-2.0

package provider

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// A fake Traceforce API for the cloud-connection tests (no API key needed).
// It holds one connection, plus one per other cloud, and answers like the nextjs routes.

const (
	fakeConnID  = "3b0c6d1e-1111-4222-8333-444455556666"
	otherConnID = "3b0c6d1e-9999-4222-8333-444455556666"
	cloud2ID    = "3b0c6d1e-2222-4222-8333-444455556666" // the connection of a second cloud
	fakeAPIKey  = "key-1"                                // the api_key the fake accepts
)

type fakeAPI struct {
	mu       sync.Mutex
	logins   []map[string]any
	auths    []string                  // Authorization of each cloud-connection call
	row      map[string]any            // nil = no connection
	others   map[string]map[string]any // connections of other clouds than row's, by id
	posts    []map[string]any
	deletes  int
	tooOld   bool // answer 426 on register
	existing bool // the next register finds a row registered before (created: false)

	// Deployment routes.
	calls              []string // "PUT deployment", "DELETE deployment", "DELETE connection", in order
	puts               []map[string]any
	oldBackend         bool // no deployment routes: a plain 404 without the API's code
	putOmitsDeployedAt bool // PUT answers without deployedAt
	sortsRegions       bool // the backend stores regions sorted (a different order than sent)
	deleteDeployment   int  // DELETE deployment answers: 0 normally, 404 "connection not found", 405 a backend without the route
}

func newFakeAPI(t *testing.T) (*fakeAPI, string) {
	f := &fakeAPI{}
	// https: the SDK logs in with an API client only over https. This process trusts the
	// test certificate until the test ends (these tests do not run in parallel).
	srv := httptest.NewTLSServer(http.HandlerFunc(f.serve))
	old := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = old; srv.Close() })
	return f, srv.URL + "/api/v1"
}

func reply(w http.ResponseWriter, status int, body any) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// set changes the stored connection, as Traceforce or another workspace would.
func (f *fakeAPI) set(key string, value any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.row[key] = value
}

// with changes the fake's settings under its lock, e.g. f.with(func() { f.deleteDeployment = 405 }).
func (f *fakeAPI) with(change func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change()
}

// lastPut is the body of the newest PUT (call under the fake's lock, e.g. in f.expect).
func (f *fakeAPI) lastPut() map[string]any { return f.puts[len(f.puts)-1] }

// expect checks what the fake API saw, under its lock.
func (f *fakeAPI) expect(check func() error) func(*terraform.State) error {
	return func(*terraform.State) error {
		f.mu.Lock()
		defer f.mu.Unlock()
		return check()
	}
}

func (f *fakeAPI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	auth := r.Header.Get("Authorization")
	notFound := map[string]string{"error": "Connection not found", "code": "connection_not_found"}

	// Login: the API client's org token (no device id).
	if r.Method == http.MethodPost && path == "/auth/token" {
		f.logins = append(f.logins, body)
		reply(w, 200, map[string]string{"access_token": "tok"})
		return
	}
	if !strings.HasPrefix(auth, "Bearer tok") && auth != "Bearer "+fakeAPIKey {
		reply(w, 401, map[string]string{"error": "Authentication required"})
		return
	}
	f.auths = append(f.auths, auth)
	if f.oldBackend && strings.HasSuffix(path, "/deployment") {
		w.WriteHeader(404)
		_, _ = w.Write([]byte("<html>404: This page could not be found.</html>"))
		return
	}
	// Like Traceforce: the org token reaches the connections of every cloud.
	conn := "/cloud-connections/"
	if f.row != nil {
		id, _ := f.row["id"].(string)
		conn += id
	}
	if f.serveOtherCloud(w, r.Method, path, body) {
		return
	}

	switch {
	case r.Method == http.MethodPost && path == "/cloud-connections":
		f.posts = append(f.posts, body)
		if f.tooOld {
			reply(w, 426, map[string]string{"error": "Collector 1.0.0 is older than 1.2.0.", "code": "collector_too_old"})
			return
		}
		created := f.row == nil && !f.existing
		if f.row == nil {
			f.row = map[string]any{"id": fakeConnID, "provider": body["provider"], "status": "pending", "name": nil, "regions": []string{}}
		}
		f.existing = false
		account, _ := body["account"].(string)
		f.row["account"] = strings.ToLower(account)
		f.row["module_version"], f.row["module_commit"] = body["module_version"], body["module_commit"]
		if name, ok := body["name"]; ok {
			f.row["name"] = name
		}
		answer := map[string]any{"created": created}
		for k, v := range f.row {
			answer[k] = v
		}
		reply(w, 200, answer)
	case f.row == nil:
		reply(w, 404, notFound)
	case r.Method == http.MethodGet && path == conn:
		reply(w, 200, f.row)
	case r.Method == http.MethodPut && path == conn+"/deployment":
		f.calls, f.puts = append(f.calls, "PUT deployment"), append(f.puts, body)
		f.row["collector_id"], f.row["identity_id"] = body["collector_id"], body["identity_id"]
		if regions, ok := body["regions"].([]any); ok {
			stored := make([]string, len(regions))
			for i, r := range regions {
				stored[i], _ = r.(string)
			}
			if f.sortsRegions {
				sort.Strings(stored)
			}
			f.row["regions"] = stored
		}
		f.row["deployed_at"] = "2026-10-30T10:00:00Z"
		if f.putOmitsDeployedAt {
			f.row["deployed_at"] = nil
		}
		reply(w, 200, f.row)
	case r.Method == http.MethodDelete && path == conn+"/deployment" && f.deleteDeployment == 404:
		reply(w, 404, notFound)
	case r.Method == http.MethodDelete && path == conn+"/deployment" && f.deleteDeployment == 405:
		w.WriteHeader(405)
	case r.Method == http.MethodDelete && path == conn+"/deployment":
		f.calls = append(f.calls, "DELETE deployment")
		f.row["collector_id"], f.row["identity_id"], f.row["deployed_at"] = nil, nil, nil
		reply(w, 200, f.row)
	case r.Method == http.MethodDelete && path == conn:
		f.calls = append(f.calls, "DELETE connection")
		f.deletes++
		f.row = nil
		reply(w, 200, map[string]bool{"disconnected": true})
	default:
		reply(w, 404, notFound)
	}
}

// serveOtherCloud answers a register for a second cloud and the calls on its
// connection; false for everything else.
func (f *fakeAPI) serveOtherCloud(w http.ResponseWriter, method, path string, body map[string]any) bool {
	if method == http.MethodPost && path == "/cloud-connections" && f.row != nil && body["provider"] != f.row["provider"] {
		if f.others == nil {
			f.others = map[string]map[string]any{}
		}
		created := f.others[cloud2ID] == nil
		if created {
			f.others[cloud2ID] = map[string]any{"id": cloud2ID, "provider": body["provider"], "status": "pending", "name": nil, "regions": []string{}}
		}
		other := f.others[cloud2ID]
		account, _ := body["account"].(string)
		other["account"] = strings.ToLower(account)
		other["module_version"], other["module_commit"] = body["module_version"], body["module_commit"]
		if name, ok := body["name"]; ok {
			other["name"] = name
		}
		answer := map[string]any{"created": created}
		for k, v := range f.others[cloud2ID] {
			answer[k] = v
		}
		reply(w, 200, answer)
		return true
	}
	other := f.others[strings.TrimPrefix(path, "/cloud-connections/")]
	switch {
	case other == nil:
		return false
	case method == http.MethodGet:
		reply(w, 200, other)
	case method == http.MethodDelete:
		delete(f.others, strings.TrimPrefix(path, "/cloud-connections/"))
		reply(w, 200, map[string]bool{"disconnected": true})
	default:
		return false
	}
	return true
}

// usedLogin says how the fake API was called: "client" (an API client login) or "api_key".
func (f *fakeAPI) usedLogin() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.logins) > 0 && len(f.auths) > 0 && f.auths[0] == "Bearer tok" {
		return "client"
	}
	if len(f.auths) > 0 && f.auths[0] == "Bearer "+fakeAPIKey {
		return "api_key"
	}
	return "none"
}

// collectorProvider is the provider block the collector Terraform uses.
func collectorProvider(endpoint string) string {
	return fmt.Sprintf(`
provider "traceforce" {
  endpoint      = %q
  client_id     = "client-1"
  client_secret = "secret-1"
}
`, endpoint)
}

// connectionConfig is the provider block and one connection; name "" leaves name out.
func connectionConfig(endpoint, cloud, account, version, name string) string {
	nameLine := ""
	if name != "" {
		nameLine = fmt.Sprintf("  name           = %q\n", name)
	}
	return collectorProvider(endpoint) + fmt.Sprintf(`
resource "traceforce_cloud_connection" "test" {
  provider_name  = %q
  account        = %q
%s  module_version = %q
}
`, cloud, account, nameLine, version)
}

func collectorConfig(endpoint, version string) string {
	return connectionConfig(endpoint, "aws", "111111111111", version, "Test")
}

const conn = "traceforce_cloud_connection.test"
