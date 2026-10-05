package models

import "time"

type MessageSenderProvider struct {
	Name     string `json:"name" gorm:"primaryKey;unique;not null"`
	Addition string `json:"addition" gorm:"type:longtext" default:"{}"`
}

type EventMessage struct {
	Event   string    `json:"event"`
	Clients []Client  `json:"clients"`
	Time    time.Time `json:"time"`
	Message string    `json:"message"`
	Emoji   string    `json:"emoji"`
	// Source overrides the route source inferred from Event. Call sites that
	// need a specific rule (subscription vs client renewal, synthetic probes)
	// set it explicitly.
	Source string `json:"source,omitempty"`
	// RuleID selects a rule-specific channel chain (load task id, synthetic
	// check id). Empty keeps the source default chain.
	RuleID string `json:"rule_id,omitempty"`
	// IncidentID links the delivery to an incident so escalation and delivery
	// bookkeeping reuse the existing incident state machine.
	IncidentID uint `json:"incident_id,omitempty"`
	// DedupeKey identifies one logical notification across retries and fallbacks.
	DedupeKey string `json:"dedupe_key,omitempty"`
}
