package hosted

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"testing"
	"uuid"

	"futo-notes-server/internal/blobframe"
)

// pair creates an invite to collection with access as d, the owner, and
// redeems it the way the futo-notes command-line client does, returning the
// agent as a device that holds the agent session and its storage refresh
// token.
func (d *device) pair(collection, access, name string) *device {
	d.t.Helper()
	token := randomToken(d.t)
	d.expect("create invite", d.api(http.MethodPost, "/api/invites",
		map[string]string{"collection_id": collection, "token": token, "access": access, "sealed_key": "c2VhbGVkLXZhdWx0LWtleQ"}, ""),
		http.StatusCreated)

	agent := &device{t: d.t, s: d.s, sub: d.sub, userAgent: "futo-notes-cli e2e", client: &http.Client{
		Timeout:       requestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	var redeemed struct {
		Token string `json:"token"`
		User  struct {
			ID string `json:"id"`
		} `json:"user"`
		CollectionID        string `json:"collection_id"`
		Access              string `json:"access"`
		SealedKey           string `json:"sealed_key"`
		StorageRefreshToken string `json:"storage_refresh_token"`
	}
	agent.expectJSON(http.MethodPost, "/api/invites/redeem", map[string]string{"token": token, "device_name": name}, &redeemed)
	if redeemed.Token == "" || redeemed.StorageRefreshToken == "" || redeemed.User.ID != d.userID ||
		redeemed.Access != access || redeemed.SealedKey != "c2VhbGVkLXZhdWx0LWtleQ" {
		d.t.Fatalf("redeem returned %+v", redeemed)
	}
	agent.token, agent.refresh, agent.userID = redeemed.Token, redeemed.StorageRefreshToken, redeemed.User.ID
	return agent
}

// TestHostedAgentPairing pairs a write agent and a read agent with a hosted
// account against the real API, storage services and MinIO: both download
// what the owner uploaded, the write agent uploads and claims a note the
// owner then downloads, and the read agent's storage token cannot upload.
func TestHostedAgentPairing(t *testing.T) {
	s := startStack(t)
	owner := s.login(t, "e2e-agent-"+uuid.NewV7().String(), "e2e owner")
	s.cleanupUser(t, owner.userID)

	var capability struct {
		Pairing *struct {
			Version int `json:"version"`
		} `json:"pairing"`
		BlobStorage string `json:"blob_storage"`
	}
	owner.expectJSON(http.MethodGet, "/", nil, &capability)
	if capability.Pairing == nil || capability.Pairing.Version != 1 || capability.BlobStorage != "regional" {
		t.Fatalf("capability %+v", capability)
	}

	owner.expectJSON(http.MethodPut, "/api/account/region", map[string]string{"region_id": "us-east"}, nil)
	collection := owner.claimCollection()
	owner.expectJSON(http.MethodPut, "/api/collections/"+collection+"/key", map[string]any{
		"key_salt": "salt", "key_kdf": map[string]any{"name": "argon2id"}, "encrypted_vault_key": "wrapped-vault-key",
	}, nil)
	ownerGrant := owner.storageToken()
	ownerNote := randomBytes(t, 4<<10)
	up := owner.upload(ownerGrant, ownerNote)
	owner.expect("owner claims a note", owner.api(http.MethodPost, objectPath(collection, ""),
		map[string]string{"receipt": up.Receipt}, ""), http.StatusCreated)

	// The write agent reads the owner's note and listens for changes.
	writer := owner.pair(collection, "write", "e2e write agent")
	writerGrant := writer.storageToken()
	if writerGrant.Region.ID != "us-east" || writerGrant.Region.Endpoint != s.storage["us-east"] {
		t.Fatalf("agent storage token for %+v", writerGrant.Region)
	}
	var pulled struct {
		Objects []object `json:"objects"`
	}
	writer.expectJSON(http.MethodGet, objectPath(collection, "")+"?sinceVersion=0", nil, &pulled)
	if len(pulled.Objects) != 1 || pulled.Objects[0].BlobKey == nil || *pulled.Objects[0].BlobKey != up.Key {
		t.Fatalf("agent pulled %+v, want the owner's note %s", pulled.Objects, up.Key)
	}
	// Its storage access token downloads nothing; a grant from the API
	// downloads its collection's blobs.
	writer.expect("agent's ungranted download", writer.do(request{method: http.MethodGet,
		url: writerGrant.Region.Endpoint + "/blobs/" + up.Key, bearer: writerGrant.AccessToken}), http.StatusNotFound)
	if got := writer.download(writer.blobGrant(collection, up.Key), up.Key); !bytes.Equal(got, ownerNote) {
		t.Fatal("agent downloaded other bytes than the owner uploaded")
	}
	ownerEvents := owner.subscribe()

	// It writes a note of its own, which the owner sees and downloads.
	agentNote := randomBytes(t, 4<<10)
	agentUpload := writer.upload(writerGrant, agentNote)
	resp := writer.api(http.MethodPost, objectPath(collection, ""), map[string]string{"receipt": agentUpload.Receipt}, uuid.NewV7().String())
	writer.expect("agent claims its upload", resp, http.StatusCreated)
	ownerEvents.next("change")
	if got := owner.download(ownerGrant, agentUpload.Key); !bytes.Equal(got, agentNote) {
		t.Fatal("owner downloaded other bytes than the agent uploaded")
	}

	// The read agent downloads both notes, one at a time and in a batch,
	// but storage refuses its upload, the API its claim, and both survive
	// a refresh token rotation.
	reader := owner.pair(collection, "read", "e2e read agent")
	readerGrant := reader.storageToken()
	readerBlobs := reader.blobGrant(collection, up.Key, agentUpload.Key)
	if got := reader.download(readerBlobs, up.Key); !bytes.Equal(got, ownerNote) {
		t.Fatal("read agent downloaded other bytes than the owner uploaded")
	}
	if frames := reader.downloadBatch(readerBlobs, up.Key, agentUpload.Key); len(frames) != 2 ||
		frames[0].Status != blobframe.OK || frames[1].Status != blobframe.OK {
		t.Fatalf("read agent's batch download: %+v", frames)
	}
	reader.expectUploadRefused(readerGrant)
	reader.expectUploadRefused(reader.storageToken())
	reader.expectForbidden(http.MethodPost, objectPath(collection, ""), map[string]string{"receipt": agentUpload.Receipt})

	// Neither agent reaches the account.
	for _, agent := range []*device{writer, reader} {
		agent.expectForbidden(http.MethodGet, "/api/account", nil)
		agent.expectForbidden(http.MethodGet, "/api/sessions", nil)
		agent.expectForbidden(http.MethodPost, "/api/invites", map[string]string{"collection_id": collection, "token": randomToken(t), "access": "write", "sealed_key": "k"})
	}

	// The owner sees both agents in its device list, and removing one ends
	// its session and its storage access.
	var listed struct {
		Sessions []struct {
			ID         string  `json:"id"`
			Kind       string  `json:"kind"`
			Access     string  `json:"access"`
			DeviceName *string `json:"device_name"`
		} `json:"sessions"`
	}
	owner.expectJSON(http.MethodGet, "/api/sessions", nil, &listed)
	var readerID string
	var kinds []string
	for _, session := range listed.Sessions {
		kinds = append(kinds, session.Kind+"/"+session.Access)
		if session.DeviceName != nil && *session.DeviceName == "e2e read agent" {
			readerID = session.ID
		}
	}
	slices.Sort(kinds)
	if !slices.Equal(kinds, []string{"agent/read", "agent/write", "device/full"}) || readerID == "" {
		t.Fatalf("sessions %+v", listed.Sessions)
	}
	owner.expect("remove the read agent", owner.api(http.MethodDelete, "/api/sessions/"+readerID, nil, ""), http.StatusNoContent)
	reader.expect("removed agent syncs", reader.api(http.MethodGet, "/api/collections", nil, ""), http.StatusUnauthorized)
	reader.expect("removed agent's storage token", reader.exchange(reader.refresh), http.StatusUnauthorized)
}

// blobGrant asks the API for a token that downloads keys of collection, as
// an agent must, and checks it grants them all.
func (d *device) blobGrant(collection string, keys ...string) storageGrant {
	d.t.Helper()
	var grant struct {
		storageGrant
		Keys []string `json:"keys"`
	}
	d.expectJSON(http.MethodPost, "/api/collections/"+collection+"/blobs/grant", map[string][]string{"keys": keys}, &grant)
	if !slices.Equal(grant.Keys, keys) || grant.AccessToken == "" {
		d.t.Fatalf("grant of %v: %+v", keys, grant)
	}
	return grant.storageGrant
}

// expectForbidden checks the API refuses method path to the device's agent
// session with 403 forbidden_for_access.
func (d *device) expectForbidden(method, path string, body any) {
	d.t.Helper()
	resp := d.api(method, path, body, "")
	var coded struct {
		Code string `json:"code"`
	}
	if resp.status != http.StatusForbidden || json.Unmarshal(resp.body, &coded) != nil || coded.Code != "forbidden_for_access" {
		d.t.Fatalf("%s %s as an agent: %d %s, want 403 forbidden_for_access", method, path, resp.status, resp.body)
	}
}
