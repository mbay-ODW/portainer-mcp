package mcp

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/mark3labs/mcp-go/server"
	"github.com/rs/zerolog/log"
)

// StartSSE begins listening for MCP protocol messages over Server-Sent Events.
// This is a blocking call that runs until the HTTP server is closed.
//
// Implementation deliberately mirrors the hero-mcp Python server: simple
// 401 with no body and no WWW-Authenticate header, no OAuth discovery
// endpoints. Auth happens entirely via OIDC token introspection against
// Authelia (or a static fallback Bearer token for Claude Desktop).
//
// Authentication (configured via env vars):
//   - MCP_API_KEY              : static Bearer token (optional fallback)
//   - OIDC_INTROSPECTION_URL   : Authelia introspection endpoint (RFC 7662)
//   - OIDC_CLIENT_ID           : client id used for introspection auth
//   - OIDC_CLIENT_SECRET       : client secret used for introspection auth
//   - OIDC_ALLOWED_CLIENT_IDS  : comma separated clients whose tokens are
//     accepted (optional; default: only OIDC_CLIENT_ID)
//
// Auth order on incoming requests:
//  1. If MCP_API_KEY is set and Authorization == "Bearer <MCP_API_KEY>" → allow
//  2. If a Bearer token is presented and OIDC vars are set → introspect; allow if active
//     and issued to an allowed client
//  3. Otherwise → 401
//
// If MCP_API_KEY is empty and OIDC is not fully configured, StartSSE returns an
// error instead of serving. ALLOW_NO_AUTH=true lets all requests pass (local
// development only).
func (s *PortainerMCPServer) StartSSE(addr string) error {
	mcpAPIKey := os.Getenv("MCP_API_KEY")
	oidcIntrospectionURL := os.Getenv("OIDC_INTROSPECTION_URL")
	oidcClientID := os.Getenv("OIDC_CLIENT_ID")
	oidcClientSecret := os.Getenv("OIDC_CLIENT_SECRET")
	// Only tokens of these clients count; otherwise every active token of the issuer would pass.
	allowedClients := allowedClientIDs(oidcClientID, os.Getenv("OIDC_ALLOWED_CLIENT_IDS"))

	authConfigured := mcpAPIKey != "" || (oidcIntrospectionURL != "" && oidcClientID != "" && oidcClientSecret != "")

	log.Info().
		Bool("static_token", mcpAPIKey != "").
		Bool("oidc_introspection", oidcIntrospectionURL != "" && oidcClientID != "" && oidcClientSecret != "").
		Msg("SSE auth config")

	// Fail closed: without any credentials configured the server must not start.
	if !authConfigured {
		switch strings.ToLower(os.Getenv("ALLOW_NO_AUTH")) {
		case "1", "true", "yes":
			log.Warn().Msg("ALLOW_NO_AUTH set - ALL requests pass unauthenticated")
		default:
			return errors.New("neither MCP_API_KEY nor a complete OIDC triple configured, refusing to start (set ALLOW_NO_AUTH=true for local dev only)")
		}
	}

	// "/sse" + "/messages/" – same convention as the Python/TS MCP SDKs and
	// the other MCP servers in this stack (used by Claude Desktop and older
	// Claude.ai clients).
	sseServer := server.NewSSEServer(s.srv,
		server.WithMessageEndpoint("/messages/"),
		server.WithSSEEndpoint("/sse"),
	)

	// Streamable HTTP transport (current MCP spec). Claude.ai probes
	// /mcp with POST/GET first; if we don't speak it the client falls into
	// a reconnect loop on /sse.
	streamableServer := server.NewStreamableHTTPServer(s.srv,
		server.WithEndpointPath("/mcp"),
	)

	authMiddleware := func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			start := time.Now()
			// Never log the header itself, not even a prefix: it is the credential.
			hasAuth := r.Header.Get("Authorization") != ""
			log.Debug().
				Str("method", r.Method).
				Str("path", r.URL.Path).
				Str("remote", r.RemoteAddr).
				Bool("authorization_present", hasAuth).
				Msg("incoming request")

			if !authConfigured {
				log.Debug().Msg("auth not configured – passing through")
				next.ServeHTTP(w, r)
				return
			}
			ok, reason := authorize(r, mcpAPIKey, oidcIntrospectionURL, oidcClientID, oidcClientSecret, allowedClients)
			if ok {
				log.Debug().Dur("auth_elapsed", time.Since(start)).Msg("auth ok")
				next.ServeHTTP(w, r)
				return
			}
			log.Warn().
				Str("method", r.Method).
				Str("path", r.URL.Path).
				Bool("authorization_present", hasAuth).
				Str("reason", reason).
				Dur("auth_elapsed", time.Since(start)).
				Msg("auth denied – returning 401")
			writeUnauthorized(w, reason)
		})
	}

	mux := http.NewServeMux()
	// Streamable HTTP (preferred by current Claude.ai clients).
	mux.Handle("/mcp", authMiddleware(streamableServer))
	// /sse: dispatch by method so a single connector URL covers both
	// transports.
	//   POST /sse  → Streamable HTTP (current spec, used by claude.ai)
	//   GET  /sse  → classic SSE handshake (Claude Desktop / older clients)
	// This matches the behaviour of the Python MCP servers in this stack
	// (hero-mcp, mail-mcp, whatsapp-mcp, paperless-mcp).
	mux.Handle("/sse", authMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			streamableServer.ServeHTTP(w, r)
			return
		}
		sseServer.SSEHandler().ServeHTTP(w, r)
	})))
	mux.Handle("/messages/", authMiddleware(sseServer.MessageHandler()))

	log.Info().Str("addr", addr).Msg("portainer-mcp SSE server listening")
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	return httpServer.ListenAndServe()
}

// authorize inspects the request's Authorization header.
// Returns (ok, reason) where reason is one of:
//   - ""               – ok, no error
//   - "no_header"      – nothing to authenticate against (initial auth)
//   - "invalid_token"  – token presented but invalid/expired/wrong scheme
//
// The reason drives the WWW-Authenticate header on the 401 response so OAuth
// clients can distinguish "refresh your token" from "start over".
func authorize(r *http.Request, staticKey, introspectURL, clientID, clientSecret string, allowedClients map[string]struct{}) (bool, string) {
	auth := r.Header.Get("Authorization")
	if auth == "" {
		log.Debug().Msg("no Authorization header")
		return false, "no_header"
	}

	if staticKey != "" && subtle.ConstantTimeCompare([]byte(auth), []byte("Bearer "+staticKey)) == 1 {
		log.Debug().Msg("static MCP_API_KEY Bearer token matched")
		return true, ""
	}

	if !strings.HasPrefix(auth, "Bearer ") {
		log.Debug().Str("scheme", strings.SplitN(auth, " ", 2)[0]).Msg("Authorization header is not a Bearer token")
		return false, "invalid_token"
	}

	if introspectURL == "" || clientID == "" || clientSecret == "" {
		log.Warn().
			Bool("introspect_url_set", introspectURL != "").
			Bool("client_id_set", clientID != "").
			Bool("client_secret_set", clientSecret != "").
			Msg("Bearer token presented but OIDC introspection not fully configured")
		return false, "invalid_token"
	}

	token := strings.TrimPrefix(auth, "Bearer ")
	if token == "" || looksLikeNonAccessToken(token) {
		log.Warn().Msg("presented token is not an access token – denying")
		return false, "invalid_token"
	}
	log.Debug().Int("token_len", len(token)).Str("introspect_url", introspectURL).Msg("calling OIDC introspection")
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	form := url.Values{}
	form.Set("token", token)
	form.Set("token_type_hint", "access_token")

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, introspectURL, strings.NewReader(form.Encode()))
	if err != nil {
		log.Error().Err(err).Msg("failed to build introspection request")
		return false, "invalid_token"
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(clientID, clientSecret)

	start := time.Now()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		log.Error().Err(err).Dur("elapsed", time.Since(start)).Msg("introspection request failed")
		return false, "invalid_token"
	}
	defer resp.Body.Close()
	log.Debug().Int("status", resp.StatusCode).Dur("elapsed", time.Since(start)).Msg("introspection HTTP response")

	if resp.StatusCode != http.StatusOK {
		log.Warn().Int("status", resp.StatusCode).Msg("introspection returned non-200 – denying")
		return false, "invalid_token"
	}

	var data map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&data); err != nil {
		log.Error().Err(err).Msg("failed to decode introspection response")
		return false, "invalid_token"
	}
	if ok, why := checkIntrospection(data, allowedClients); !ok {
		log.Warn().Str("why", why).Msg("OIDC token rejected – denying")
		return false, "invalid_token"
	}
	log.Debug().Msg("OIDC token active and issued to an allowed client – allowing")
	return true, ""
}

// writeUnauthorized writes a 401 response.
//
//   - reason == "invalid_token": include an RFC 6750
//     `WWW-Authenticate: Bearer error="invalid_token"` challenge so the
//     OAuth client (Claude.ai) runs the silent refresh-token flow
//     instead of doing a full reconnect.
//   - reason == "no_header" (or anything else): emit a naked 401 with
//     NO WWW-Authenticate header. A `Bearer realm="…"` challenge here
//     would short-circuit Claude.ai's OAuth discovery (which expects a
//     plain 401 to fall through to /.well-known/oauth-authorization-
//     server lookup).
func writeUnauthorized(w http.ResponseWriter, reason string) {
	if reason == "invalid_token" {
		w.Header().Set(
			"WWW-Authenticate",
			`Bearer realm="portainer-mcp", error="invalid_token", error_description="The access token expired or is invalid"`,
		)
	}
	http.Error(w, "Unauthorized", http.StatusUnauthorized)
}
