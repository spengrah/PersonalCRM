//go:build integration_testdb

// Assertion-store route ABSENCE pin against the PRODUCTION route tree.
//
// KNW-092 is an invariant over the ENTIRE application route set: no HTTP
// endpoint other than the timeline item assertions read, the bench's
// judgment and Threads routes, and the MCP endpoint, whose knowledge tools
// read and write the store, exposes assertions, graph nodes, edges,
// predicates, or provenance.
// A handler-level test cannot prove an absence claim — only enumerating the
// real router built by the real registerRoutes can. This file reuses the
// oauth_routes_boundary_test.go wire-chain harness (buildRouterForOAuthWiring)
// so the enumerated tree is exactly what run() would serve for each config
// shape.
package main

import (
	"personal-crm/backend/tests/testsupport"
	"slices"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// assertionStoreStems are lowercase substrings that mark a route as exposing
// the assertion store. Substring (not whole-segment) matching is deliberate:
// a rename like /graph-nodes or /assertion-list must still trip the scan.
// Each stem is derived from the KNW-092 statement text and the internal
// package surface it names:
//
//   - "assert":     assertions themselves (internal/repository/assertion.go,
//     AssertService) — also covers "assertion"/"assertions".
//   - "graph":      the knowledge graph as a whole (buildGraphCore, the graph
//     wire stack).
//   - "node":       graph nodes (internal/repository/node.go).
//   - "edge":       graph edges (assertion subject→object links). This stem
//     is also a substring of "knowledge", which is intentional: a /knowledge
//     route would itself be a second read of the assertion store.
//   - "predicate":  predicates (internal/repository/predicate.go).
//   - "provenance": assertion provenance, named directly by the spec text.
//   - "judgment":   decision-model judgments, claims and reviews, which are
//     assertions; only the judgment and Threads routes may expose them.
//
// False-positive audit (why substring matching is safe here): the current
// production route set was inspected route-by-route and NO legitimate path
// other than the allowed reads contains any of these stems. The known-route
// sanity assertions below keep the scan honest — an empty or gutted route table
// cannot silently pass, and assertionStoreRead must itself be registered.
var assertionStoreStems = []string{
	"assert",
	"graph",
	"node",
	"edge",
	"predicate",
	"provenance",
	"judgment",
}

// assertionStoreRead is the timeline route allowed to expose the assertion
// store: the read-only assertions beside a timeline item's displayed content.
const assertionStoreRead = "GET /api/v1/timeline-items/:kind/:id/assertions"

// judgmentRoutes are the routes over judgments: the runs and judgments reads,
// the review of one outcome, Confirm Nones on one night, and the Threads tab's
// routes, whose thread reads carry a run's judgments compiled for review.
var judgmentRoutes = []string{
	"GET /api/v1/judgment-runs",
	"GET /api/v1/judgments",
	"POST /api/v1/judgment-outcomes/:id/review",
	"POST /api/v1/judgments/:id/confirm-nones",
	"GET /api/v1/threads",
	"GET /api/v1/threads/:thread_id",
	"GET /api/v1/review-runs",
	"POST /api/v1/threads/:thread_id/flag-labels",
	"POST /api/v1/threads/:thread_id/clearing-labels",
	"POST /api/v1/threads/:thread_id/close",
}

// mcpRoute is the MCP endpoint, whose knowledge tools (list_facts,
// assert_fact, list_proposals and review_proposal) read and write the
// assertion store. Which tools expose the store is the registry's, not the
// route's.
const mcpRoute = "POST /mcp"

// testJudgmentRoutes record and read judgments for browser tests while no
// method runs. registerRoutes serves them only under CRM_ENV testing or test.
var testJudgmentRoutes = []string{
	"POST /api/v1/test/judgment-runs",
	"GET /api/v1/test/judgment-obligations",
}

// allowedAssertionStoreRoutes are the only routes that may expose the
// assertion store.
var allowedAssertionStoreRoutes = slices.Concat([]string{assertionStoreRead, mcpRoute}, judgmentRoutes, testJudgmentRoutes)

// requireNoAssertionStoreRoutes scans every registered route path other than
// the allowed ones for the forbidden stems and fails naming the offending
// route.
func requireNoAssertionStoreRoutes(t *testing.T, routes gin.RoutesInfo) {
	t.Helper()
	for _, route := range routes {
		if slices.Contains(allowedAssertionStoreRoutes, route.Method+" "+route.Path) {
			continue
		}
		lower := strings.ToLower(route.Path)
		for _, stem := range assertionStoreStems {
			assert.NotContains(t, lower, stem,
				"route %s %s exposes an assertion-store surface (forbidden stem %q) — only %v may",
				route.Method, route.Path, stem, allowedAssertionStoreRoutes)
		}
	}
}

// requireKnownRoutes guards the scan's own harness: the route table must be
// nonzero and contain known-legit routes, so a rename or registration failure
// that empties the tree cannot make the absence scan vacuously green.
func requireKnownRoutes(t *testing.T, routes gin.RoutesInfo, wantPresent []string) {
	t.Helper()
	require.NotEmpty(t, routes, "production route table must not be empty")
	registered := make(map[string]bool, len(routes))
	for _, route := range routes {
		registered[route.Method+" "+route.Path] = true
	}
	for _, want := range wantPresent {
		require.True(t, registered[want],
			"known-legit route %s must be present — its absence means the router under scan is not the production route tree", want)
	}
}

// requireRouteAbsent proves a config shape actually SHRINKS the route tree.
// The disabled shape asserts a sync-only route is missing: if the feature
// flag were ignored (both shapes serving the identical, always-enabled
// router), the absence scan alone would pass on both shapes and prove
// nothing about the minimal tree — this assertion fails that defect loudly.
func requireRouteAbsent(t *testing.T, routes gin.RoutesInfo, wantAbsent string) {
	t.Helper()
	for _, route := range routes {
		require.NotEqual(t, wantAbsent, route.Method+" "+route.Path,
			"sync-only route %s must be absent from this config shape — its presence means the feature flag did not shape the route tree", wantAbsent)
	}
}

// TestKnowledgeRouteAbsence_AssertionStoreInvisible enumerates the FULL
// production router per config shape and asserts it serves the judgment
// routes and that no route path but the allowed ones touches the assertion
// store. The enabled shape is the maximal route surface (external
// sync on, both providers configured — the largest tree run() can serve); the
// disabled shape pins the invariant on the minimal tree too.
func TestKnowledgeRouteAbsence_AssertionStoreInvisible(t *testing.T) {
	t.Parallel()
	testsupport.RequireDatabase(t)

	t.Run("maximal route surface exposes no other assertion-store route", func(t *testing.T) {
		// spec: KNW-092
		t.Parallel()
		cfg := oauthWiringConfig(t)
		cfg.Features.EnableExternalSync = true
		router := buildRouterForOAuthWiring(t, cfg)

		routes := router.Routes()
		requireKnownRoutes(t, routes, append([]string{
			"GET /health",
			"GET /api/v1/contacts",
			// Sync-only route: proves this shape really is the maximal
			// (external-sync-enabled) surface, not the disabled tree.
			"GET /api/v1/auth/google/callback",
		}, allowedAssertionStoreRoutes...))
		requireNoAssertionStoreRoutes(t, routes)
	})

	t.Run("external-sync-disabled surface exposes no other assertion-store route", func(t *testing.T) {
		// spec: KNW-092
		t.Parallel()
		cfg := oauthWiringConfig(t)
		cfg.Features.EnableExternalSync = false
		router := buildRouterForOAuthWiring(t, cfg)

		routes := router.Routes()
		requireKnownRoutes(t, routes, append([]string{
			"GET /health",
			"GET /api/v1/contacts",
		}, allowedAssertionStoreRoutes...))
		// Distinguishability guard: the disabled tree must really be the
		// minimal shape, not the enabled tree served twice.
		requireRouteAbsent(t, routes, "GET /api/v1/auth/google/callback")
		requireNoAssertionStoreRoutes(t, routes)
	})
}
