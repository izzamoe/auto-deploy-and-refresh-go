package auth

// RED skeleton for T022 (replaced by the registry in T023).

// RouteScope is the scope decision for one route template.
type RouteScope struct{}

// RouteClass is how a route is authorized.
type RouteClass int

// ScopeRegistry maps "METHOD /template" to its scope decision.
var ScopeRegistry = map[string]RouteScope{}

// Route lists outside the scope registry.
var (
	PublicRoutes        = map[string]bool{}
	SessionOnlyRoutes   = map[string]bool{}
	WebhookSecretRoutes = map[string]bool{}
	LegacyOnlyRoutes    = map[string]bool{}
)

// ClassifyRoute returns the decision for a route; ok=false means "no decision".
func ClassifyRoute(method, template string) (RouteClass, bool) { return 0, false }
