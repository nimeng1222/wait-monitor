package clients

import "time"

// CalculateExpiryTime derives the next expiry timestamp from the purchase/start
// date and the configured billing cycle. Calendar-based periods stay aligned
// with month/year boundaries instead of drifting by a fixed day count.
func CalculateExpiryTime(baseTime time.Time, billingCycle int) (time.Time, bool) {
	if baseTime.IsZero() || billingCycle <= 0 {
		return time.Time{}, false
	}

	switch {
	case billingCycle >= 27 && billingCycle <= 32:
		return baseTime.AddDate(0, 1, 0), true
	case billingCycle >= 87 && billingCycle <= 95:
		return baseTime.AddDate(0, 3, 0), true
	case billingCycle >= 175 && billingCycle <= 185:
		return baseTime.AddDate(0, 6, 0), true
	case billingCycle >= 360 && billingCycle <= 370:
		return baseTime.AddDate(1, 0, 0), true
	case billingCycle >= 720 && billingCycle <= 750:
		return baseTime.AddDate(2, 0, 0), true
	case billingCycle >= 1080 && billingCycle <= 1150:
		return baseTime.AddDate(3, 0, 0), true
	case billingCycle >= 1800 && billingCycle <= 1850:
		return baseTime.AddDate(5, 0, 0), true
	default:
		return baseTime.AddDate(0, 0, billingCycle), true
	}
}
