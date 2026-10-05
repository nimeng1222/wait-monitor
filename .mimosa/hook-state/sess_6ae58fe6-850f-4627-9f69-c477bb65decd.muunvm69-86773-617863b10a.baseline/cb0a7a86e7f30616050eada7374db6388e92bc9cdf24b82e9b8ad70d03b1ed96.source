package models

// Notification sources shared by the router, the admin API and the frontend.
// Every existing SendEvent call site maps onto exactly one of these; unknown
// events fall back to NotificationRouteSourceGeneric so single-channel setups
// keep working without any route rows.
const (
	NotificationRouteSourceOffline      = "offline"
	NotificationRouteSourceLoad         = "load"
	NotificationRouteSourceTraffic      = "traffic"
	NotificationRouteSourceExpire       = "expire"
	NotificationRouteSourceRenewal      = "renewal"
	NotificationRouteSourceSubscription = "subscription"
	NotificationRouteSourceSession      = "session"
	NotificationRouteSourceSynthetic    = "synthetic"
	NotificationRouteSourceGeneric      = "generic"
)

// NotificationRouteSources lists every valid route source in a stable order so
// the admin API and the frontend can render the same enumeration.
var NotificationRouteSources = []string{
	NotificationRouteSourceOffline,
	NotificationRouteSourceLoad,
	NotificationRouteSourceTraffic,
	NotificationRouteSourceExpire,
	NotificationRouteSourceRenewal,
	NotificationRouteSourceSubscription,
	NotificationRouteSourceSession,
	NotificationRouteSourceSynthetic,
	NotificationRouteSourceGeneric,
}

// IsValidNotificationRouteSource reports whether source is a known route source.
func IsValidNotificationRouteSource(source string) bool {
	for _, candidate := range NotificationRouteSources {
		if candidate == source {
			return true
		}
	}
	return false
}

// NotificationRoute binds one notification source to an ordered channel chain.
// Providers[0] is the primary channel; the remaining entries are the fallback
// order used when a provider keeps failing. EscalationProviders receive the
// alert once the incident stays unrecovered for EscalationMinutes.
//
// RuleID scopes the route to a single rule (load task id, synthetic check id)
// so one source can override the default chain for specific rules. Empty RuleID
// is the source default. Resolution order for a delivery is rule override ->
// source default -> legacy notification_method single channel.
//
// An absent, disabled, or empty route makes the source fall back to the legacy
// notification_method single-channel configuration.
type NotificationRoute struct {
	Id                  uint        `json:"id" gorm:"primaryKey;autoIncrement"`
	Source              string      `json:"source" gorm:"type:varchar(32);not null;uniqueIndex:idx_notification_routes_source_rule"`
	RuleID              string      `json:"rule_id" gorm:"type:varchar(64);not null;default:'';uniqueIndex:idx_notification_routes_source_rule"`
	Enabled             bool        `json:"enabled" gorm:"not null;default:true"`
	Providers           StringArray `json:"providers" gorm:"type:longtext"`
	EscalationProviders StringArray `json:"escalation_providers" gorm:"type:longtext"`
	EscalationMinutes   int         `json:"escalation_minutes" gorm:"not null;default:0"`
	CooldownSeconds     int         `json:"cooldown_seconds" gorm:"not null;default:0"`
	CreatedAt           LocalTime   `json:"created_at" gorm:"not null"`
	UpdatedAt           LocalTime   `json:"updated_at" gorm:"not null"`
}

// TableName keeps the table name stable regardless of future struct renames.
func (NotificationRoute) TableName() string {
	return "notification_routes"
}
