/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package fleet

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClaim_ParsesNodeAndSendsClaimKey(t *testing.T) {
	var gotAuth, gotPath string
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"n1","machineID":"mid","hostname":"h1","phase":"Online"}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "tok")
	node, err := c.Claim(context.Background(), "grp", "ck")
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if gotAuth != "Bearer tok" {
		t.Errorf("Authorization = %q, want Bearer tok", gotAuth)
	}
	if gotPath != "/api/v1/groups/grp/claim" {
		t.Errorf("path = %q", gotPath)
	}
	if gotBody["claimKey"] != "ck" {
		t.Errorf("claimKey = %q", gotBody["claimKey"])
	}
	if node.ID != "n1" || node.Hostname != "h1" || node.Phase != PhaseOnline {
		t.Errorf("node = %+v", node)
	}
}

func TestClaim_NoCapacityClassified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"group empty","code":"NoCapacity"}`))
	}))
	defer srv.Close()

	_, err := New(srv.URL, "tok").Claim(context.Background(), "grp", "ck")
	if err == nil {
		t.Fatal("expected error")
	}
	if !IsNoCapacity(err) {
		t.Errorf("IsNoCapacity(%v) = false, want true", err)
	}
}

func TestApplyCloudConfig_SendsConfigArg(t *testing.T) {
	var gotPath string
	var gotBody createCommandDTO
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","command":"apply-cloud-config","phase":"Pending"}`))
	}))
	defer srv.Close()

	cmd, err := New(srv.URL, "tok").ApplyCloudConfig(context.Background(), "n1", "#cloud-config\n")
	if err != nil {
		t.Fatalf("ApplyCloudConfig: %v", err)
	}
	if gotPath != "/api/v1/nodes/n1/commands" {
		t.Errorf("path = %q", gotPath)
	}
	if gotBody.Command != CommandApplyCloudConfig || gotBody.Args[ApplyCloudConfigArg] != "#cloud-config\n" {
		t.Errorf("body = %+v", gotBody)
	}
	if cmd.ID != "c1" {
		t.Errorf("cmd = %+v", cmd)
	}
}

func TestRelease_ParsesReleased(t *testing.T) {
	var gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"released":true}`))
	}))
	defer srv.Close()

	released, err := New(srv.URL, "tok").Release(context.Background(), "n1", "ck")
	if err != nil {
		t.Fatalf("Release: %v", err)
	}
	if gotPath != "/api/v1/nodes/n1/release" {
		t.Errorf("path = %q", gotPath)
	}
	if !released {
		t.Errorf("released = false, want true")
	}
}

func TestGetNode_NotFoundClassified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}))
	defer srv.Close()

	_, err := New(srv.URL, "tok").GetNode(context.Background(), "nope")
	if !IsNotFound(err) {
		t.Errorf("IsNotFound(%v) = false, want true", err)
	}
}

func TestResolveGroupID(t *testing.T) {
	const groupsBody = `[{"id":"grp-uuid-1","name":"control-plane"},{"id":"grp-uuid-2","name":"workers"}]`

	tests := []struct {
		name       string
		ref        string
		wantID     string
		wantErr    bool
		wantNotFnd bool
	}{
		{name: "resolves by name", ref: "workers", wantID: "grp-uuid-2"},
		{name: "resolves by id", ref: "grp-uuid-1", wantID: "grp-uuid-1"},
		{name: "no match is not found", ref: "does-not-exist", wantErr: true, wantNotFnd: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(groupsBody))
			}))
			defer srv.Close()

			id, err := New(srv.URL, "tok").ResolveGroupID(context.Background(), tt.ref)
			if gotPath != "/api/v1/groups" {
				t.Errorf("path = %q, want /api/v1/groups", gotPath)
			}
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
				if IsNotFound(err) != tt.wantNotFnd {
					t.Errorf("IsNotFound(%v) = %v, want %v", err, IsNotFound(err), tt.wantNotFnd)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveGroupID: %v", err)
			}
			if id != tt.wantID {
				t.Errorf("id = %q, want %q", id, tt.wantID)
			}
		})
	}
}

// GetCommands must carry AuroraBoot's createdAt through, so a caller can tell an
// old apply-cloud-config from the one it just queued.
func TestGetCommands_ParsesCreatedAt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"id":"c1","command":"apply-cloud-config","phase":"Failed","result":"denied","createdAt":"2026-09-09T20:30:10.103935894Z"},
			{"id":"c2","command":"apply-cloud-config","phase":"Completed","createdAt":"2026-09-09T20:46:38.315150766Z"}
		]`))
	}))
	defer srv.Close()

	cmds, err := New(srv.URL, "tok").GetCommands(context.Background(), "n1")
	if err != nil {
		t.Fatalf("GetCommands: %v", err)
	}
	if len(cmds) != 2 {
		t.Fatalf("got %d commands, want 2", len(cmds))
	}
	if cmds[0].CreatedAt == nil || cmds[1].CreatedAt == nil {
		t.Fatalf("createdAt not parsed: %+v", cmds)
	}
	if !cmds[1].CreatedAt.After(*cmds[0].CreatedAt) {
		t.Errorf("c2 (%v) should be newer than c1 (%v)", cmds[1].CreatedAt, cmds[0].CreatedAt)
	}
}

// AuroraBoot refuses a release whose key does not match the node's claim with 409
// and code "ClaimMismatch". A no-capacity claim is also a 409, so the two must be
// told apart by the code, not by the status.
func TestRelease_ClaimMismatchClassified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":"node is claimed by a different key","code":"ClaimMismatch"}`))
	}))
	defer srv.Close()

	_, err := New(srv.URL, "tok").Release(context.Background(), "node-1", "old-key")
	if err == nil {
		t.Fatal("expected error")
	}
	if !IsClaimMismatch(err) {
		t.Errorf("IsClaimMismatch(%v) = false, want true", err)
	}
	if IsNoCapacity(err) {
		t.Errorf("a claim mismatch must not read as no capacity")
	}
	if IsClaimMismatch(NoCapacityError()) {
		t.Errorf("a no-capacity 409 must not read as a claim mismatch")
	}
}

func TestGetNode_ParsesReportedAddresses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"n1","hostname":"h1","phase":"Online",` +
			`"addresses":[{"type":"InternalIP","address":"10.0.0.7"},` +
			`{"type":"ExternalIP","address":"203.0.113.9"}]}`))
	}))
	defer srv.Close()

	node, err := New(srv.URL, "tok").GetNode(context.Background(), "n1")
	if err != nil {
		t.Fatalf("GetNode: %v", err)
	}
	want := []NodeAddress{
		{Type: AddressInternalIP, Address: "10.0.0.7"},
		{Type: AddressExternalIP, Address: "203.0.113.9"},
	}
	if len(node.Addresses) != len(want) {
		t.Fatalf("addresses = %+v, want %+v", node.Addresses, want)
	}
	for i := range want {
		if node.Addresses[i] != want[i] {
			t.Errorf("addresses[%d] = %+v, want %+v", i, node.Addresses[i], want[i])
		}
	}
}

func TestClaim_ParsesReportedAddresses(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"n1","hostname":"h1","phase":"Online",` +
			`"addresses":[{"type":"InternalIP","address":"10.0.0.7"}]}`))
	}))
	defer srv.Close()

	node, err := New(srv.URL, "tok").Claim(context.Background(), "grp", "ck")
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if len(node.Addresses) != 1 || node.Addresses[0].Address != "10.0.0.7" {
		t.Errorf("addresses = %+v, want one InternalIP 10.0.0.7", node.Addresses)
	}
}

// A node that reports no addresses at all must stay valid: the field is optional
// on the AuroraBoot side and older agents never send it.
func TestGetNode_NoAddressesIsNotAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"n1","hostname":"h1","phase":"Online"}`))
	}))
	defer srv.Close()

	node, err := New(srv.URL, "tok").GetNode(context.Background(), "n1")
	if err != nil {
		t.Fatalf("GetNode: %v", err)
	}
	if node.Addresses != nil {
		t.Errorf("addresses = %+v, want nil", node.Addresses)
	}
}

func TestUpgrade_SendsTheSource(t *testing.T) {
	var gotPath string
	var gotBody createCommandDTO
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c2","command":"upgrade","phase":"Pending"}`))
	}))
	defer srv.Close()

	cmd, err := New(srv.URL, "tok").Upgrade(context.Background(), "n1", "oci:registry.example/kairos:v2")
	if err != nil {
		t.Fatalf("Upgrade: %v", err)
	}
	if gotPath != "/api/v1/nodes/n1/commands" {
		t.Errorf("path = %q", gotPath)
	}
	if gotBody.Command != CommandUpgrade || gotBody.Args[UpgradeSourceArg] != "oci:registry.example/kairos:v2" {
		t.Errorf("body = %+v", gotBody)
	}
	if cmd.ID != "c2" {
		t.Errorf("cmd = %+v", cmd)
	}
}

func TestGetNode_ParsesBootAndUpgradeState(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"n1","phase":"Online","bootState":"passive",` +
			`"osRelease":{"KAIROS_VERSION":"v2.0.0"},"upgradeState":"failed",` +
			`"upgradeRequestedAt":"2026-12-17T10:00:00Z","lastUpgrade":"2026-12-16T10:00:00Z"}`))
	}))
	defer srv.Close()

	node, err := New(srv.URL, "tok").GetNode(context.Background(), "n1")
	if err != nil {
		t.Fatalf("GetNode: %v", err)
	}
	if node.BootState != BootStatePassive || node.OSRelease[OSReleaseVersion] != "v2.0.0" ||
		node.UpgradeState != UpgradeStateFailed || node.UpgradeRequestedAt == nil || node.LastUpgrade == nil {
		t.Errorf("node = %+v", node)
	}
}
