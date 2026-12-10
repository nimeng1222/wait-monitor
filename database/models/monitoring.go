package models

// Incident is one fault cycle. Fingerprint stays stable for a source while the
// cycle is open; recovery closes it and a later failure creates a new row.
type Incident struct {
	Id                          uint      `json:"id" gorm:"primaryKey;autoIncrement"`
	Fingerprint                 string    `json:"fingerprint" gorm:"type:varchar(255);not null;index"`
	SourceType                  string    `json:"source_type" gorm:"type:varchar(32);not null;index"`
	SourceID                    string    `json:"source_id" gorm:"type:varchar(64);not null;index"`
	RuleID                      string    `json:"rule_id" gorm:"type:varchar(64);not null;default:'';index"`
	ResourceType                string    `json:"resource_type" gorm:"type:varchar(32);not null;default:'';index"`
	ResourceID                  string    `json:"resource_id" gorm:"type:varchar(255);not null;default:'';index"`
	NodeUUID                    string    `json:"node_uuid" gorm:"type:varchar(36);not null;default:'';index"`
	Title                       string    `json:"title" gorm:"type:varchar(255);not null"`
	Message                     string    `json:"message" gorm:"type:text;not null"`
	Severity                    string    `json:"severity" gorm:"type:varchar(16);not null;default:'warning';index"`
	Status                      string    `json:"status" gorm:"type:varchar(16);not null;default:'open';index"`
	FirstSeenAt                 LocalTime `json:"first_seen_at" gorm:"not null;index"`
	LastSeenAt                  LocalTime `json:"last_seen_at" gorm:"not null;index"`
	AcknowledgedAt              LocalTime `json:"acknowledged_at"`
	AcknowledgedBy              string    `json:"acknowledged_by" gorm:"type:varchar(36);not null;default:''"`
	MutedAt                     LocalTime `json:"muted_at"`
	MutedUntil                  LocalTime `json:"muted_until" gorm:"index"`
	MutedBy                     string    `json:"muted_by" gorm:"type:varchar(36);not null;default:''"`
	MuteMode                    string    `json:"mute_mode" gorm:"type:varchar(16);not null;default:''"`
	ResolvedAt                  LocalTime `json:"resolved_at"`
	OccurrenceCount             int       `json:"occurrence_count" gorm:"not null;default:1"`
	NotificationCount           int       `json:"notification_count" gorm:"not null;default:0"`
	LastNotifiedAt              LocalTime `json:"last_notified_at"`
	NotificationSent            bool      `json:"notification_sent" gorm:"not null;default:false"`
	RecoveryNotificationPending bool      `json:"recovery_notification_pending" gorm:"not null;default:false;index"`
	RecoveryNotificationSent    bool      `json:"recovery_notification_sent" gorm:"not null;default:false"`
	Suppressed                  bool      `json:"suppressed" gorm:"not null;default:false;index"`
}

// IncidentEvent is an immutable operator/system timeline entry for an incident.
type IncidentEvent struct {
	Id         uint      `json:"id" gorm:"primaryKey;autoIncrement"`
	IncidentID uint      `json:"incident_id" gorm:"not null;index"`
	Type       string    `json:"type" gorm:"type:varchar(32);not null;index"`
	ActorUUID  string    `json:"actor_uuid" gorm:"type:varchar(36);not null;default:''"`
	Message    string    `json:"message" gorm:"type:text;not null;default:''"`
	CreatedAt  LocalTime `json:"created_at" gorm:"not null;index"`
}

// SyntheticCheck describes a server-side availability probe. Target uses a
// type-specific format: URL for HTTP, host:port for TCP/TLS, and a hostname for DNS.
// review-2026-09-20 R07: Enabled defaults belong to API input, not GORM zero-value substitution.
type SyntheticCheck struct {
	Id                          uint      `json:"id" gorm:"primaryKey;autoIncrement"`
	Name                        string    `json:"name" gorm:"type:varchar(255);not null;index"`
	Type                        string    `json:"type" gorm:"type:varchar(12);not null;index"`
	Target                      string    `json:"target" gorm:"type:varchar(2048);not null"`
	Method                      string    `json:"method" gorm:"type:varchar(8);not null;default:'GET'"`
	ExpectedStatus              int       `json:"expected_status" gorm:"not null;default:200"`
	ExpectedValue               string    `json:"expected_value" gorm:"type:text"`
	DNSRecordType               string    `json:"dns_record_type" gorm:"type:varchar(8);not null;default:'A'"`
	TLSWarnDays                 int       `json:"tls_warn_days" gorm:"not null;default:14"`
	IntervalSeconds             int       `json:"interval_seconds" gorm:"not null;default:60"`
	TimeoutSeconds              int       `json:"timeout_seconds" gorm:"not null;default:10"`
	FailureThreshold            int       `json:"failure_threshold" gorm:"not null;default:3"`
	RecoveryThreshold           int       `json:"recovery_threshold" gorm:"not null;default:2"`
	CooldownSeconds             int       `json:"cooldown_seconds" gorm:"not null;default:1800"`
	NotificationEnabled         bool      `json:"notification_enabled" gorm:"not null;default:true"`
	RecoveryNotificationEnabled bool      `json:"recovery_notification_enabled" gorm:"not null;default:true"`
	Enabled                     bool      `json:"enabled" gorm:"not null;index"`
	ConsecutiveFailures         int       `json:"consecutive_failures" gorm:"not null;default:0"`
	ConsecutiveSuccesses        int       `json:"consecutive_successes" gorm:"not null;default:0"`
	LastSuccess                 bool      `json:"last_success" gorm:"not null;default:false"`
	LastLatencyMS               int64     `json:"last_latency_ms" gorm:"not null;default:0"`
	LastMessage                 string    `json:"last_message" gorm:"type:text"`
	LastStatus                  string    `json:"last_status" gorm:"type:varchar(32);not null;default:'';index"`
	LastCheckedAt               LocalTime `json:"last_checked_at" gorm:"index"`
	LastNotifiedAt              LocalTime `json:"last_notified_at"`
	OpenAIRelayID               uint      `json:"relay_id,omitempty" gorm:"not null;default:0;index:idx_synthetic_openai_relay_model,unique,where:open_ai_relay_id > 0"`
	Model                       string    `json:"model,omitempty" gorm:"type:varchar(255);not null;default:'';index:idx_synthetic_openai_relay_model,unique,where:open_ai_relay_id > 0"`
	LatencyThresholdMS          int64     `json:"latency_threshold_ms,omitempty" gorm:"not null;default:2000"`
}

type SyntheticResult struct {
	// review-2026-12-10: removed redundant single-column indexes on check_id, success, status;
	// composite indexes in dbcore.go cover all query patterns.
	Id              uint      `json:"id" gorm:"primaryKey;autoIncrement"`
	CheckID         uint      `json:"check_id" gorm:"not null"`
	CheckedAt       LocalTime `json:"checked_at" gorm:"not null;index"`
	Success         bool      `json:"success" gorm:"not null"`
	LatencyMS       int64     `json:"latency_ms" gorm:"not null;default:0"`
	Status          string    `json:"status" gorm:"type:varchar(32);not null;default:''"`
	HTTPStatus      int       `json:"http_status" gorm:"not null;default:0"`
	Message         string    `json:"message" gorm:"type:text"`
	CertificateEnds LocalTime `json:"certificate_ends"`
}

// OpenAIRelay stores one OpenAI-compatible upstream. The API key is never
// serialized and is encrypted before it reaches this model.
type OpenAIRelay struct {
	Id                          uint   `json:"id" gorm:"primaryKey;autoIncrement"`
	Name                        string `json:"name" gorm:"type:varchar(255);not null;uniqueIndex"`
	BaseURL                     string `json:"base_url" gorm:"type:varchar(2048);not null"`
	APIKeyCiphertext            string `json:"-" gorm:"type:text;not null"`
	IntervalSeconds             int    `json:"interval_seconds" gorm:"not null;default:300"`
	TimeoutSeconds              int    `json:"timeout_seconds" gorm:"not null;default:30"`
	LatencyThresholdMS          int64  `json:"latency_threshold_ms" gorm:"not null;default:2000"`
	FailureThreshold            int    `json:"failure_threshold" gorm:"not null;default:3"`
	RecoveryThreshold           int    `json:"recovery_threshold" gorm:"not null;default:2"`
	CooldownSeconds             int    `json:"cooldown_seconds" gorm:"not null;default:1800"`
	NotificationEnabled         bool   `json:"notification_enabled" gorm:"not null;default:true"`
	RecoveryNotificationEnabled bool   `json:"recovery_notification_enabled" gorm:"not null;default:true"`
	Enabled                     bool   `json:"enabled" gorm:"not null;index"`
}

// MaintenanceWindow suppresses incident escalation and notifications while
// probes continue to execute and persist results. Empty CheckIDs means global.
type MaintenanceWindow struct {
	Id        uint        `json:"id" gorm:"primaryKey;autoIncrement"`
	Name      string      `json:"name" gorm:"type:varchar(255);not null"`
	StartsAt  LocalTime   `json:"starts_at" gorm:"not null;index"`
	EndsAt    LocalTime   `json:"ends_at" gorm:"not null;index"`
	CheckIDs  StringArray `json:"check_ids" gorm:"type:longtext"`
	NodeUUIDs StringArray `json:"node_uuids" gorm:"type:longtext"`
	Enabled   bool        `json:"enabled" gorm:"not null;index"`
}
