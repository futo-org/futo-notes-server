package main

import (
	"futo-notes-server/internal/auth"
	"futo-notes-server/internal/syncapi"
)

// routeAccess is the least access each /api route needs: the routes both
// servers serve, plus the logins and the blob routes only this server has. A
// route missing here is full-only, and TestEveryAPIRouteDeclaresItsAccess
// fails until it is listed, so letting an agent reach a new route is a
// conscious choice.
var routeAccess = syncapi.NewRouteAccess(syncapi.RouteAccess{
	"POST " + devLoginPath:      syncapi.AccessPublic,
	"POST " + passwordLoginPath: syncapi.AccessPublic,

	"POST /api/blobs/batch":                             auth.AccessRead,
	"GET /api/blobs/{userId}/{blobId}":                  auth.AccessRead,
	"POST /api/collections/{id}/blob-objects":           auth.AccessWrite,
	"PUT /api/collections/{id}/blob-objects/{objectId}": auth.AccessWrite,
	"POST /api/collections/{id}/blob-objects/batch":     auth.AccessWrite,
	"POST /api/blobs":                                   auth.AccessWrite,
	"DELETE /api/blobs/{userId}/{blobId}":               auth.AccessWrite,
})
