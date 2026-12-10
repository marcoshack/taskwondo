package main

import (
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/rs/zerolog"
	"golang.org/x/time/rate"

	"github.com/marcoshack/taskwondo/internal/handler"
	"github.com/marcoshack/taskwondo/internal/middleware"
)

// newOAuthLimiter is the per-IP limiter of the OAuth protocol routes: IPv6
// clients are keyed on their /64, refusals use the OAuth error format, and a
// request whose client_secret_basic verifies (skipBasic) passes uncharged:
// it is the remote MCP server, charged per grant in the token handler.
func newOAuthLimiter(perMinute, burst int, ips *middleware.ClientIPResolver, skipBasic func(string) bool) func(http.Handler) http.Handler {
	opts := middleware.RateLimitOptions{
		Key:    ips.IPKey64,
		Reject: middleware.WriteOAuthRateLimited,
	}
	if skipBasic != nil {
		opts.Skip = func(r *http.Request) bool {
			h := r.Header.Get("Authorization")
			return h != "" && skipBasic(h)
		}
	}
	return middleware.RateLimitWith(rate.Limit(float64(perMinute)/60), burst, opts)
}

// routerDeps is everything newRouter mounts. Building the router in one
// function lets tests walk exactly the routes main serves.
type routerDeps struct {
	logger     zerolog.Logger
	corsOrigin string

	authMW            func(http.Handler) http.Handler
	authLimiter       func(http.Handler) http.Handler
	oauthLimiter      func(http.Handler) http.Handler
	registerLimiter   func(http.Handler) http.Handler
	namespaceMW       func(http.Handler) http.Handler
	excludeCustomerMW func(http.Handler) http.Handler

	health         *handler.HealthHandler
	auth           *handler.AuthHandler
	projects       *handler.ProjectHandler
	workflows      *handler.WorkflowHandler
	queues         *handler.QueueHandler
	teams          *handler.TeamHandler
	oncall         *handler.OncallHandler
	savedSearches  *handler.SavedSearchHandler
	milestones     *handler.MilestoneHandler
	items          *handler.WorkItemHandler
	userSettings   *handler.UserSettingHandler
	systemSettings *handler.SystemSettingHandler
	admin          *handler.AdminHandler
	sla            *handler.SLAHandler
	escalations    *handler.EscalationHandler
	inbox          *handler.InboxHandler
	stats          *handler.StatsHandler
	search         *handler.SearchHandler
	namespaces     *handler.NamespaceHandler
	invites        *handler.InviteHandler
	portal         *handler.PortalHandler
	metricsHandler http.Handler
	oauth          *handler.OAuthServerHandler
}

// newRouter builds the API's router.
func newRouter(d routerDeps) *chi.Mux {
	health, auth, projects, workflows, queues, teams, oncall, savedSearches, milestones, items, userSettings, systemSettings, admin, sla, escalations, inbox, stats, search, namespaces, invites, portal, metricsHandler, oauth := d.health, d.auth, d.projects, d.workflows, d.queues, d.teams, d.oncall, d.savedSearches, d.milestones, d.items, d.userSettings, d.systemSettings, d.admin, d.sla, d.escalations, d.inbox, d.stats, d.search, d.namespaces, d.invites, d.portal, d.metricsHandler, d.oauth

	r := chi.NewRouter()

	// Global middleware
	r.Use(middleware.RequestID)
	r.Use(middleware.Logging(d.logger))
	r.Use(middleware.Recovery)
	r.Use(middleware.CORS(d.corsOrigin, middleware.OAuthPublicPaths...))
	r.Use(middleware.SecurityHeaders)
	r.Use(middleware.BodyLimit(1 << 20)) // 1MB limit for non-multipart requests
	r.Use(middleware.Metrics)

	// Health checks (unauthenticated)
	r.Get("/healthz", health.Healthz)
	r.Get("/readyz", health.Readyz)

	// Prometheus metrics (authenticated via system API key)
	r.With(d.authMW).Get("/metrics", metricsHandler.ServeHTTP)

	// OAuth metadata documents live on the root router, where RFC 8414 and
	// RFC 9728 fix their paths.
	r.Get("/.well-known/oauth-authorization-server", oauth.Metadata)
	r.Get("/.well-known/oauth-protected-resource/api", oauth.ProtectedResourceMetadata)

	// API v1 routes
	r.Route("/api/v1", func(r chi.Router) {
		// Public auth routes (rate-limited)
		authLimiter := d.authLimiter
		r.With(authLimiter).Post("/auth/login", auth.Login)
		r.With(authLimiter).Post("/auth/register", auth.Register)
		r.With(authLimiter).Post("/auth/verify-email", auth.VerifyEmail)
		r.With(authLimiter).Post("/auth/forgot-password", auth.ForgotPassword)
		r.With(authLimiter).Post("/auth/reset-password", auth.ResetPassword)
		r.Get("/auth/providers", auth.AuthProviders)
		// Rate-limited: the OAuth URL endpoint creates a signed state token and
		// hits the configured providers per-call. Unlimited invocations could
		// be used to probe provider availability or exhaust state storage.
		r.With(authLimiter).Get("/auth/{provider}", auth.OAuthAuth)
		r.With(authLimiter).Post("/auth/{provider}/callback", auth.OAuthCallback)

		// OAuth protocol routes: unauthenticated by design (a client redeeming a
		// code has no credential yet), under their own per-IP limiter so app
		// refreshes and the login form never starve each other. Registration
		// also has a stricter limiter of its own.
		r.With(d.oauthLimiter).Post("/oauth/token", oauth.Token)
		r.With(d.oauthLimiter).Post("/oauth/revoke", oauth.Revoke)
		r.With(d.oauthLimiter, d.registerLimiter).Post("/oauth/register", oauth.Register)

		// Public settings (unauthenticated)
		r.Get("/settings/public", systemSettings.GetPublic)

		// Public invite info (unauthenticated) — resolves project or namespace invites.
		// Rate-limited to prevent enumeration of valid invite codes.
		r.With(authLimiter).Get("/invites/{code}", invites.GetInviteInfo)

		// Public avatar serving (loaded by <img> tags which can't send JWT)
		r.Get("/users/{userId}/avatar", auth.GetUserAvatar)

		// Authenticated routes
		r.Group(func(r chi.Router) {
			r.Use(d.authMW)

			r.Post("/auth/refresh", auth.Refresh)
			r.Post("/auth/logout", auth.Logout)
			r.Get("/auth/me", auth.Me)
			r.Post("/auth/change-password", auth.ChangePassword)

			// OAuth consent (web session only, enforced by the handler) and
			// Connected apps.
			r.Get("/oauth/authorize/client", oauth.AuthorizeClient)
			r.Post("/oauth/authorize", oauth.Authorize)
			r.Get("/oauth/grants", oauth.ListGrants)
			r.Delete("/oauth/grants/{grantId}", oauth.RevokeGrant)
			r.Delete("/oauth/grants/{grantId}/sessions/{sessionId}", oauth.RevokeSession)

			// User profile
			r.Patch("/user/profile", auth.UpdateProfile)
			r.Post("/user/avatar", auth.UploadAvatar)
			r.Delete("/user/avatar", auth.DeleteAvatar)

			// API key management
			r.Get("/user/api-keys", auth.ListAPIKeys)
			r.Post("/user/api-keys", auth.CreateAPIKey)
			r.Patch("/user/api-keys/{keyId}", auth.RenameAPIKey)
			r.Delete("/user/api-keys/{keyId}", auth.DeleteAPIKey)

			// Connected OAuth accounts
			r.Get("/user/connected-accounts", auth.ListConnectedAccounts)
			r.Delete("/user/connected-accounts/{accountId}", auth.UnlinkConnectedAccount)

			// Global user preferences
			r.Route("/user/preferences", func(r chi.Router) {
				r.Get("/", userSettings.ListGlobal)
				r.Route("/{key}", func(r chi.Router) {
					r.Get("/", userSettings.GetGlobal)
					r.Put("/", userSettings.SetGlobal)
					r.Delete("/", userSettings.DeleteGlobal)
				})
			})

			// User inbox
			r.Route("/user/inbox", func(r chi.Router) {
				r.Get("/", inbox.List)
				r.Post("/", inbox.Add)
				r.Get("/count", inbox.Count)
				r.Delete("/completed", inbox.ClearCompleted)
				r.Route("/{inboxItemId}", func(r chi.Router) {
					r.Delete("/", inbox.Remove)
					r.Patch("/", inbox.Reorder)
				})
			})

			// User watchlist
			r.Get("/user/watchlist", items.ListWatchedItemIDs)

			// User search (scoped to co-project members)
			r.Get("/users", auth.SearchUsers)
			r.Get("/users/search", auth.SearchUsersDeprecated) // deprecated — use /users

			// Accept invite (authenticated) — resolves project or namespace invites
			r.Post("/invites/{code}/accept", invites.AcceptInvite)

			// Semantic search
			r.Get("/search", search.Search)

			// Namespaces
			r.Route("/namespaces", func(r chi.Router) {
				r.Get("/", namespaces.List)
				r.Post("/", namespaces.Create)
				r.Route("/{slug}", func(r chi.Router) {
					r.Get("/", namespaces.Get)
					r.Patch("/", namespaces.Update)
					r.Delete("/", namespaces.Delete)
					r.Route("/members", func(r chi.Router) {
						r.Get("/", namespaces.ListMembers)
						r.Post("/", namespaces.AddMember)
						r.Put("/{userId}", namespaces.UpdateMemberRole)
						r.Delete("/{userId}", namespaces.RemoveMember)
					})
					r.Route("/invites", func(r chi.Router) {
						r.Get("/", namespaces.ListInvites)
						r.Post("/", namespaces.CreateInvite)
						r.Delete("/{inviteId}", namespaces.DeleteInvite)
					})
					r.Post("/projects/{projectKey}/migrate", namespaces.MigrateProject)
				})
			})

			// Projects (cross-namespace, no namespace middleware — returns all projects)
			r.Get("/"+handler.PathProjects, projects.List)

			// Projects (namespace-scoped)
			r.Route("/{namespace}/"+handler.PathProjects, func(r chi.Router) {
				r.Use(d.namespaceMW)
				r.Get("/", projects.List)
				r.Post("/", projects.Create)
				r.Route("/{projectKey}", func(r chi.Router) {
					// User settings (e.g. notifications preferences) must be accessible
					// to every project member, including users with the customer role,
					// so they are registered outside the ExcludeCustomer group below.
					r.Route("/"+handler.PathUserSettings, func(r chi.Router) {
						r.Get("/", userSettings.List)
						r.Route("/{key}", func(r chi.Router) {
							r.Get("/", userSettings.Get)
							r.Put("/", userSettings.Set)
							r.Delete("/", userSettings.Delete)
						})
					})

					// All other project-scoped routes exclude customer role users.
					r.Group(func(r chi.Router) {
						r.Use(d.excludeCustomerMW)
						r.Get("/", projects.Get)
						r.Patch("/", projects.Update)
						r.Delete("/", projects.Delete)
						r.Route("/"+handler.PathMembers, func(r chi.Router) {
							r.Get("/", projects.ListMembers)
							r.Post("/", projects.AddMember)
							r.Patch("/{userId}", projects.UpdateMemberRole)
							r.Delete("/{userId}", projects.RemoveMember)
						})
						r.Route("/"+handler.PathInvites, func(r chi.Router) {
							r.Get("/", projects.ListInvites)
							r.Post("/", projects.CreateInvite)
							r.Delete("/{inviteId}", projects.DeleteInvite)
						})
						r.Route("/"+handler.PathTypeWorkflows, func(r chi.Router) {
							r.Get("/", projects.ListTypeWorkflows)
							r.Put("/{type}", projects.UpdateTypeWorkflow)
						})
						r.Route("/"+handler.PathWorkflows, func(r chi.Router) {
							r.Get("/", workflows.ListProjectWorkflows)
							r.Get("/statuses", workflows.ListAvailableStatuses)
							r.Post("/", workflows.CreateProjectWorkflow)
							r.Route("/{workflowId}", func(r chi.Router) {
								r.Get("/", workflows.GetProjectWorkflow)
								r.Patch("/", workflows.UpdateProjectWorkflow)
								r.Delete("/", workflows.DeleteProjectWorkflow)
							})
						})
						r.Route("/"+handler.PathQueues, func(r chi.Router) {
							r.Get("/", queues.List)
							r.Post("/", queues.Create)
							r.Route("/{queueId}", func(r chi.Router) {
								r.Get("/", queues.Get)
								r.Patch("/", queues.Update)
								r.Delete("/", queues.Delete)
								r.Route("/categories", func(r chi.Router) {
									r.Get("/", queues.ListCategories)
									r.Post("/", queues.CreateCategory)
									r.Route("/{categoryId}", func(r chi.Router) {
										r.Patch("/", queues.UpdateCategory)
										r.Delete("/", queues.DeleteCategory)
									})
								})
								r.Route("/teams", func(r chi.Router) {
									r.Get("/", queues.ListQueueTeams)
									r.Post("/", queues.AssignQueueTeam)
									r.Delete("/{teamId}", queues.UnassignQueueTeam)
								})
							})
						})
						r.Route("/"+handler.PathTeams, func(r chi.Router) {
							r.Get("/", teams.List)
							r.Post("/", teams.Create)
							r.Route("/{teamId}", func(r chi.Router) {
								r.Get("/", teams.Get)
								r.Patch("/", teams.Update)
								r.Delete("/", teams.Delete)
								r.Route("/members", func(r chi.Router) {
									r.Get("/", teams.ListMembers)
									r.Post("/", teams.AddMember)
									r.Delete("/{userId}", teams.RemoveMember)
								})
								r.Route("/"+handler.PathOncall, func(r chi.Router) {
									r.Get("/", oncall.Get)
									r.Post("/", oncall.Create)
									r.Patch("/", oncall.Update)
									r.Delete("/", oncall.Delete)
									r.Get("/history", oncall.ListHistory)
									r.Route("/overrides", func(r chi.Router) {
										r.Post("/", oncall.CreateOverride)
										r.Get("/", oncall.ListOverrides)
										r.Route("/{overrideId}", func(r chi.Router) {
											r.Patch("/", oncall.UpdateOverride)
											r.Delete("/", oncall.DeleteOverride)
										})
									})
								})
							})
						})
						r.Route("/"+handler.PathSavedSearches, func(r chi.Router) {
							r.Get("/", savedSearches.List)
							r.Post("/", savedSearches.Create)
							r.Route("/{searchId}", func(r chi.Router) {
								r.Patch("/", savedSearches.Update)
								r.Delete("/", savedSearches.Delete)
							})
						})
						r.Route("/"+handler.PathSLATargets, func(r chi.Router) {
							r.Get("/", sla.List)
							r.Put("/", sla.BulkUpsert)
							r.Delete("/{targetId}", sla.Delete)
						})
						r.Route("/"+handler.PathEscalationLists, func(r chi.Router) {
							r.Get("/", escalations.List)
							r.Post("/", escalations.Create)
							r.Get("/mappings", escalations.ListMappings)
							r.Put("/mappings/{type}", escalations.UpdateMapping)
							r.Delete("/mappings/{type}", escalations.DeleteMapping)
							r.Route("/{listId}", func(r chi.Router) {
								r.Get("/", escalations.Get)
								r.Put("/", escalations.Update)
								r.Delete("/", escalations.Delete)
							})
						})
						r.Route("/"+handler.PathMilestones, func(r chi.Router) {
							r.Get("/", milestones.List)
							r.Post("/", milestones.Create)
							r.Route("/{milestoneId}", func(r chi.Router) {
								r.Get("/", milestones.Get)
								r.Patch("/", milestones.Update)
								r.Delete("/", milestones.Delete)
								r.Get("/stats", milestones.Stats)
							})
						})
						r.Route("/"+handler.PathStats, func(r chi.Router) {
							r.Get("/timeline", stats.Timeline)
						})
						r.Route("/"+handler.PathItems, func(r chi.Router) {
							r.Get("/", items.List)
							r.Post("/", items.Create)
							r.Route("/{itemNumber}", func(r chi.Router) {
								r.Get("/", items.Get)
								r.Patch("/", items.Update)
								r.Delete("/", items.Delete)
								r.Route("/"+handler.PathComments, func(r chi.Router) {
									r.Get("/", items.ListComments)
									r.Post("/", items.CreateComment)
									r.Patch("/{commentId}", items.UpdateComment)
									r.Delete("/{commentId}", items.DeleteComment)
								})
								r.Route("/"+handler.PathDescriptionRevisions, func(r chi.Router) {
									r.Get("/", items.ListDescriptionRevisions)
									r.Get("/{revId}", items.GetDescriptionRevision)
								})
								r.Route("/"+handler.PathRelations, func(r chi.Router) {
									r.Get("/", items.ListRelations)
									r.Post("/", items.CreateRelation)
									r.Delete("/{relationId}", items.DeleteRelation)
								})
								r.Route("/"+handler.PathAttachments, func(r chi.Router) {
									r.Get("/", items.ListAttachments)
									r.Post("/", items.UploadAttachment)
									r.Get("/{attachmentId}", items.DownloadAttachment)
									r.Patch("/{attachmentId}", items.UpdateAttachmentComment)
									r.Delete("/{attachmentId}", items.DeleteAttachment)
								})
								r.Route("/"+handler.PathTimeEntries, func(r chi.Router) {
									r.Get("/", items.ListTimeEntries)
									r.Post("/", items.CreateTimeEntry)
									r.Patch("/{timeEntryId}", items.UpdateTimeEntry)
									r.Delete("/{timeEntryId}", items.DeleteTimeEntry)
								})
								r.Route("/"+handler.PathWatchers, func(r chi.Router) {
									r.Get("/", items.ListWatchers)
									r.Post("/", items.AddWatcher)
									r.Delete("/{userId}", items.RemoveWatcher)
								})
								r.Post("/watch", items.ToggleWatch)
								r.Get("/"+handler.PathEvents, items.ListEvents)
							})
						})
					})
				})
			})

			// Portal routes (customer-facing)
			r.Route("/portal/{namespace}/projects/{projectKey}", func(r chi.Router) {
				r.Get("/queues", portal.ListQueues)
				r.Route("/tickets", func(r chi.Router) {
					r.Post("/", portal.CreateTicket)
					r.Get("/", portal.ListTickets)
					r.Route("/{itemNumber}", func(r chi.Router) {
						r.Get("/", portal.GetTicket)
						r.Patch("/", portal.UpdateTicket)
						r.Get("/comments", portal.ListComments)
						r.Post("/comments", portal.AddComment)
						r.Get("/events", portal.ListEvents)
						r.Route("/attachments", func(r chi.Router) {
							r.Get("/", portal.ListAttachments)
							r.Post("/", portal.UploadAttachment)
							r.Get("/{attachmentId}", portal.DownloadAttachment)
							r.Patch("/{attachmentId}", portal.UpdateAttachmentComment)
							r.Delete("/{attachmentId}", portal.DeleteAttachment)
						})
					})
				})
			})

			// Admin routes (requires admin role)
			r.Route("/admin", func(r chi.Router) {
				r.Use(middleware.RequireAdmin)
				r.Route("/api-keys", func(r chi.Router) {
					r.Get("/", auth.ListSystemAPIKeys)
					r.Post("/", auth.CreateSystemAPIKey)
					r.Patch("/{keyId}", auth.RenameSystemAPIKey)
					r.Delete("/{keyId}", auth.DeleteSystemAPIKey)
				})
				r.Route("/workflows", func(r chi.Router) {
					r.Get("/", workflows.List)
					r.Get("/statuses", workflows.ListSystemStatuses)
					r.Post("/", workflows.Create)
					r.Route("/{workflowId}", func(r chi.Router) {
						r.Get("/", workflows.Get)
						r.Get("/transitions", workflows.ListTransitions)
						r.Patch("/", workflows.Update)
						r.Delete("/", workflows.Delete)
					})
				})
				r.Route("/users", func(r chi.Router) {
					r.Get("/", admin.ListUsers)
					r.Post("/", admin.CreateUser)
					r.Route("/{userId}", func(r chi.Router) {
						r.Patch("/", admin.UpdateUser)
						r.Post("/reset-password", admin.ResetUserPassword)
						r.Route("/projects", func(r chi.Router) {
							r.Get("/", admin.ListUserProjects)
							r.Post("/", admin.AddUserToProject)
							r.Patch("/{projectId}", admin.UpdateUserProjectRole)
							r.Delete("/{projectId}", admin.RemoveUserFromProject)
						})
					})
				})
				r.Get("/stats", admin.GetStats)
				r.Get("/projects", admin.ListAllProjects)
				r.Get("/namespaces", admin.ListAllNamespaces)
				r.Route("/settings", func(r chi.Router) {
					r.Get("/", systemSettings.List)
					r.Route("/smtp_config", func(r chi.Router) {
						r.Get("/", systemSettings.GetSMTP)
						r.Put("/", systemSettings.SetSMTP)
						r.Post("/test", systemSettings.TestSMTP)
					})
					r.Route("/oauth_config/{provider}", func(r chi.Router) {
						r.Get("/", systemSettings.GetOAuthConfig)
						r.Put("/", systemSettings.SetOAuthConfig)
					})
					r.Route("/{key}", func(r chi.Router) {
						r.Get("/", systemSettings.Get)
						r.Put("/", systemSettings.Set)
						r.Delete("/", systemSettings.Delete)
					})
				})
			})
		})
	})

	return r
}
