package syncapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"futo-notes-server/internal/auth"
	"futo-notes-server/internal/db"
	"futo-notes-server/internal/events"
	"futo-notes-server/internal/invites"
)

// maxPairingBody caps the JSON body of the invite create and redeem routes.
const maxPairingBody = 16 << 10

// PairingRoutes serves agent pairing and the session list, the same on both
// servers. Each server mounts Routes behind its authentication, and Redeem,
// which needs no session, ahead of it.
type PairingRoutes struct {
	database *db.DB
	hub      *events.Hub
	issue    invites.IssueStorageToken
	limiter  *auth.RateLimiter
}

// NewPairingRoutes returns the pairing routes over database, ending removed
// sessions' event streams on hub. issue is nil unless the server's blobs live
// in regional storage: then it issues each new agent session's storage
// refresh token, which the redeem response carries.
func NewPairingRoutes(database *db.DB, hub *events.Hub, issue invites.IssueStorageToken) *PairingRoutes {
	return &PairingRoutes{database: database, hub: hub, issue: issue, limiter: auth.NewRateLimiter()}
}

// Route is one route a server mounts under /api.
type Route struct {
	Method  string
	Pattern string
	Handler http.HandlerFunc
}

// Routes are the pairing routes that need a session, with patterns relative
// to /api: the invites (but redeem) and the session list.
func (p *PairingRoutes) Routes() []Route {
	return []Route{
		{http.MethodPost, "/invites", p.handleCreateInvite},
		{http.MethodGet, "/invites", p.handleListInvites},
		{http.MethodGet, "/invites/{id}", p.handleGetInvite},
		{http.MethodDelete, "/invites/{id}", p.handleCancelInvite},
		{http.MethodGet, "/sessions", p.handleListSessions},
		{http.MethodDelete, "/sessions/{id}", p.handleDeleteSession},
	}
}

// RedeemPattern is where an agent redeems an invite, relative to /api.
const RedeemPattern = "/invites/redeem"

// inviteResponse is an invite as the invite routes return it. Session is the
// session the invite created, while it still exists.
type inviteResponse struct {
	ID        string            `json:"id"`
	Access    auth.Access       `json:"access"`
	CreatedAt time.Time         `json:"created_at"`
	ExpiresAt time.Time         `json:"expires_at"`
	Status    invites.Status    `json:"status"`
	UsedAt    *time.Time        `json:"used_at"`
	Session   *auth.SessionInfo `json:"session"`
}

func newInviteResponse(i invites.Invite, session *auth.SessionInfo) inviteResponse {
	return inviteResponse{
		ID:        i.ID,
		Access:    i.Access,
		CreatedAt: i.CreatedAt,
		ExpiresAt: i.ExpiresAt,
		Status:    i.Status(time.Now()),
		UsedAt:    i.UsedAt,
		Session:   session,
	}
}

type oneInviteResponse struct {
	Invite inviteResponse `json:"invite"`
}

type invitesResponse struct {
	Invites []inviteResponse `json:"invites"`
}

// handleCreateInvite serves POST /api/invites.
func (p *PairingRoutes) handleCreateInvite(w http.ResponseWriter, r *http.Request) {
	var body struct {
		CollectionID string      `json:"collection_id"`
		Token        string      `json:"token"`
		Access       auth.Access `json:"access"`
		SealedKey    string      `json:"sealed_key"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPairingBody)).Decode(&body); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid json")
		return
	}
	switch {
	case body.CollectionID == "":
		WriteError(w, http.StatusBadRequest, "collection_id is required")
		return
	case !invites.ValidToken(body.Token):
		WriteError(w, http.StatusBadRequest, "invalid token")
		return
	case body.Access != auth.AccessRead && body.Access != auth.AccessWrite:
		WriteError(w, http.StatusBadRequest, "invalid access")
		return
	case body.SealedKey == "" || len(body.SealedKey) > invites.MaxSealedKey:
		WriteError(w, http.StatusBadRequest, "invalid sealed_key")
		return
	}
	invite, err := invites.Create(r.Context(), p.database, SessionFrom(r).User.ID, body.CollectionID, body.Token, body.Access, body.SealedKey)
	if errors.Is(err, invites.ErrCollectionNotFound) {
		WriteError(w, http.StatusNotFound, "not found")
		return
	}
	if errors.Is(err, invites.ErrNoVaultKey) {
		WriteCodedError(w, http.StatusConflict, "vault_key_missing", "the collection has no vault key yet")
		return
	}
	if errors.Is(err, invites.ErrTooMany) {
		WriteCodedError(w, http.StatusConflict, "too_many_invites", "too many pending invites")
		return
	}
	if err != nil {
		ServerError(w, r, "creating invite", err)
		return
	}
	WriteJSON(w, http.StatusCreated, oneInviteResponse{Invite: newInviteResponse(invite, nil)})
}

// handleListInvites serves GET /api/invites: the caller's pending invites.
func (p *PairingRoutes) handleListInvites(w http.ResponseWriter, r *http.Request) {
	pending, err := invites.Pending(r.Context(), p.database, SessionFrom(r).User.ID)
	if err != nil {
		ServerError(w, r, "listing invites", err)
		return
	}
	response := invitesResponse{Invites: make([]inviteResponse, 0, len(pending))}
	for _, i := range pending {
		response.Invites = append(response.Invites, newInviteResponse(i, nil))
	}
	WriteJSON(w, http.StatusOK, response)
}

// handleGetInvite serves GET /api/invites/{id}, in any status.
func (p *PairingRoutes) handleGetInvite(w http.ResponseWriter, r *http.Request) {
	caller := SessionFrom(r)
	invite, err := invites.Get(r.Context(), p.database, caller.User.ID, r.PathValue("id"))
	if errors.Is(err, invites.ErrNotFound) {
		WriteError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		ServerError(w, r, "getting invite", err)
		return
	}
	var session *auth.SessionInfo
	if invite.SessionID != nil {
		s, err := auth.GetSession(r.Context(), p.database, caller.User.ID, *invite.SessionID)
		switch {
		case err == nil:
			s.Current = s.ID == caller.ID
			session = &s
		case !errors.Is(err, auth.ErrNoSession):
			ServerError(w, r, "getting invite session", err)
			return
		}
	}
	WriteJSON(w, http.StatusOK, oneInviteResponse{Invite: newInviteResponse(invite, session)})
}

// handleCancelInvite serves DELETE /api/invites/{id}.
func (p *PairingRoutes) handleCancelInvite(w http.ResponseWriter, r *http.Request) {
	err := invites.Cancel(r.Context(), p.database, SessionFrom(r).User.ID, r.PathValue("id"))
	if errors.Is(err, invites.ErrNotFound) {
		WriteError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		ServerError(w, r, "cancelling invite", err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// redeemResponse is the body of a successful redeem: the agent's session
// token and what it needs to open the vault.
type redeemResponse struct {
	Token        string      `json:"token"`
	User         auth.User   `json:"user"`
	CollectionID string      `json:"collection_id"`
	Access       auth.Access `json:"access"`
	SealedKey    string      `json:"sealed_key"`
	// StorageRefreshToken is the agent's storage refresh token, on a server
	// whose blobs live in regional storage; absent elsewhere.
	StorageRefreshToken string `json:"storage_refresh_token,omitempty"`
}

// Redeem serves POST /api/invites/redeem, which needs no session, rate
// limited per client address. Every token that names no pending invite gets
// the same 404.
func (p *PairingRoutes) Redeem(w http.ResponseWriter, r *http.Request) {
	RateLimited(p.limiter, p.redeem)(w, r)
}

func (p *PairingRoutes) redeem(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Token      string `json:"token"`
		DeviceName string `json:"device_name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPairingBody)).Decode(&body); err != nil {
		WriteError(w, http.StatusBadRequest, "invalid json")
		return
	}
	name := strings.TrimSpace(body.DeviceName)
	if name == "" || utf8.RuneCountInString(name) > auth.MaxDeviceName {
		WriteError(w, http.StatusBadRequest, "device_name must be 1 to 100 characters")
		return
	}
	redeemed, err := invites.Redeem(r.Context(), p.database, body.Token, invites.Device{
		Name: name, IP: RemoteIP(r), UserAgent: r.UserAgent(),
	}, p.issue)
	if errors.Is(err, invites.ErrInvalid) {
		WriteCodedError(w, http.StatusNotFound, "invite_invalid", "invite is not valid")
		return
	}
	if err != nil {
		ServerError(w, r, "redeeming invite", err)
		return
	}
	WriteJSON(w, http.StatusOK, redeemResponse{
		Token:        redeemed.Token,
		User:         redeemed.User,
		CollectionID: redeemed.CollectionID,
		Access:       redeemed.Access,
		SealedKey:    redeemed.SealedKey,

		StorageRefreshToken: redeemed.StorageRefreshToken,
	})
}

// pairPage is what an agent that fetched a pairing link reads.
const pairPage = `This is a FUTO Notes pairing link. It connects a device or coding agent to
someone's FUTO Notes vault on this server, without a password.

The link only works in full. The part after "#" carries the key that unlocks
the notes, and it is never sent to the server, so this page cannot see it.
If you only have the part before "#", ask the person who gave you the link
for all of it.

To connect, install the futo-notes command-line client, as
https://gitlab.futo.org/futo-notes/futo-notes/-/raw/main/apps/cli/README.md
says, and run:

  futo-notes init ~/futo-notes
  futo-notes auth pair --name "<a name for yourself>" '<the full link, including the part after #>'

A link works once, and expires 30 minutes after it was made.
`

// HandlePairPage serves GET /pair/{token}: a static explanation for an agent
// that fetched a pairing link. It does not look the token up.
func HandlePairPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(pairPage))
}

// sessionsResponse is the body of GET /api/sessions.
type sessionsResponse struct {
	Sessions []auth.SessionInfo `json:"sessions"`
}

// handleListSessions serves GET /api/sessions: the caller's live sessions,
// most recently used first.
func (p *PairingRoutes) handleListSessions(w http.ResponseWriter, r *http.Request) {
	caller := SessionFrom(r)
	sessions, err := auth.ListSessions(r.Context(), p.database, caller.User.ID)
	if err != nil {
		ServerError(w, r, "listing sessions", err)
		return
	}
	for i := range sessions {
		sessions[i].Current = sessions[i].ID == caller.ID
	}
	WriteJSON(w, http.StatusOK, sessionsResponse{Sessions: sessions})
}

// handleDeleteSession serves DELETE /api/sessions/{id}: it signs the session
// out and ends the sync event streams it holds. Whatever else the server
// keeps for the session (the hosted storage refresh tokens) references it
// with ON DELETE CASCADE and goes with it.
func (p *PairingRoutes) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	userID, sessionID := SessionFrom(r).User.ID, r.PathValue("id")
	err := auth.DeleteUserSession(r.Context(), p.database, userID, sessionID)
	if errors.Is(err, auth.ErrNoSession) {
		WriteError(w, http.StatusNotFound, "not found")
		return
	}
	if err != nil {
		ServerError(w, r, "deleting session", err)
		return
	}
	// The hub holds session ids in their stored, lower-case form.
	p.hub.End(events.SessionEnd{UserID: userID, SessionID: strings.ToLower(sessionID)})
	w.WriteHeader(http.StatusNoContent)
}
