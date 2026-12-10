package admin

import (
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/models"
	"github.com/wait/wait/database/subscriptions"
)

const (
	defaultSubscriptionListLimit = 500
	maxSubscriptionListLimit     = 500
	maxSubscriptionListPage      = 100000
)

func daysInYear(t time.Time) float64 {
	year := t.Year()
	start := time.Date(year, time.January, 1, 0, 0, 0, 0, t.Location())
	next := start.AddDate(1, 0, 0)
	return next.Sub(start).Hours() / 24
}

// AddSubscription 新增订阅
func AddSubscription(c *gin.Context) {
	// 写前校验 requesterUUID（review-2026-07-21 N3）：避免操作生效后才发现未授权、跳过审计日志
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req models.Subscription
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "请求参数无效", err)
		return
	}
	if req.SubscriptionName == "" {
		api.RespondError(c, http.StatusBadRequest, "订阅名称不能为空")
		return
	}

	id, err := subscriptions.CreateSubscription(req)
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "创建订阅失败", err)
		return
	}

	auditlog.Log(c.ClientIP(), requesterUUID, "create subscription:"+req.SubscriptionName, "info")
	api.RespondSuccess(c, gin.H{"id": id})
}

// ListSubscriptions 获取订阅列表（带上限分页 limit <= 500；review-2026-12-10）
func ListSubscriptions(c *gin.Context) {
	limit := defaultSubscriptionListLimit
	if rawLimit := strings.TrimSpace(c.Query("limit")); rawLimit != "" {
		parsed, err := strconv.Atoi(rawLimit)
		if err != nil || parsed <= 0 {
			api.RespondError(c, http.StatusBadRequest, "Invalid limit parameter")
			return
		}
		if parsed > maxSubscriptionListLimit {
			parsed = maxSubscriptionListLimit
		}
		limit = parsed
	}
	page := 1
	if rawPage := strings.TrimSpace(c.Query("page")); rawPage != "" {
		parsed, err := strconv.Atoi(rawPage)
		if err != nil || parsed <= 0 || parsed > maxSubscriptionListPage {
			api.RespondError(c, http.StatusBadRequest, "Invalid page parameter")
			return
		}
		page = parsed
	}

	subs, err := subscriptions.GetAllSubscriptions()
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "获取订阅列表失败", err)
		return
	}
	total := len(subs)
	offset := (page - 1) * limit
	var paged []models.Subscription
	if offset >= total {
		paged = []models.Subscription{}
	} else {
		end := offset + limit
		if end > total {
			end = total
		}
		paged = subs[offset:end]
	}
	c.Header("X-Page", strconv.Itoa(page))
	c.Header("X-Limit", strconv.Itoa(limit))
	c.Header("X-Total-Count", strconv.Itoa(total))
	api.RespondSuccess(c, paged)
}

// EditSubscription 编辑订阅
func EditSubscription(c *gin.Context) {
	// 写前校验 requesterUUID（review-2026-07-21 N3）
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}

	idStr := c.Param("id")
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil || id == 0 {
		api.RespondError(c, http.StatusBadRequest, "无效的订阅 ID")
		return
	}

	// 使用字段白名单绑定（review-2026-07-21 N5）：防止 mass assignment
	var input subscriptions.SubscriptionUpdateInput
	if err := c.ShouldBindJSON(&input); err != nil {
		api.RespondErrorInternal(c, http.StatusBadRequest, "请求参数无效", err)
		return
	}

	if err := subscriptions.UpdateSubscriptionFields(uint(id), input); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "更新订阅失败", err)
		return
	}

	auditlog.Log(c.ClientIP(), requesterUUID, "edit subscription id:"+idStr, "info")
	api.RespondSuccess(c, nil)
}

// RemoveSubscription 删除订阅
func RemoveSubscription(c *gin.Context) {
	// 写前校验 requesterUUID（review-2026-07-21 N3）
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, http.StatusUnauthorized, "Unauthorized")
		return
	}

	idStr := c.Param("id")
	id, err := strconv.ParseUint(idStr, 10, 64)
	if err != nil || id == 0 {
		api.RespondError(c, http.StatusBadRequest, "无效的订阅 ID")
		return
	}

	if err := subscriptions.DeleteSubscription(uint(id)); err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "删除订阅失败", err)
		return
	}

	auditlog.Log(c.ClientIP(), requesterUUID, "delete subscription id:"+idStr, "warn")
	api.RespondSuccess(c, nil)
}

// GetSubscriptionStats 获取订阅汇总统计
// 返回：按币种分组的原始价格、月成本、年成本，以及即将到期/已过期列表
func GetSubscriptionStats(c *gin.Context) {
	subs, err := subscriptions.GetAllSubscriptions()
	if err != nil {
		api.RespondErrorInternal(c, http.StatusInternalServerError, "获取统计数据失败", err)
		return
	}

	now := time.Now()
	sevenDaysLater := now.Add(7 * 24 * time.Hour)
	yearDays := daysInYear(now)

	// currencyStats 按币种分组统计
	type CurrencyStat struct {
		Currency    string  `json:"currency"`
		TotalPrice  float64 `json:"total_price"`  // 原始价格汇总
		MonthlyCost float64 `json:"monthly_cost"` // 月成本折算
		YearlyCost  float64 `json:"yearly_cost"`  // 年成本折算
		Count       int     `json:"count"`
	}

	statsMap := make(map[string]*CurrencyStat)
	var expiring []models.Subscription // 7天内即将到期
	var expired []models.Subscription  // 已过期

	for _, sub := range subs {
		// 统计即将到期（7天内且未过期）
		renewalTime := time.Time(sub.NextRenewalAt)
		if !renewalTime.IsZero() {
			if renewalTime.Before(sevenDaysLater) && !renewalTime.Before(now) {
				expiring = append(expiring, sub)
			}
			if renewalTime.Before(now) {
				expired = append(expired, sub)
			}
		}

		// 价格统计：只统计 price > 0 的订阅
		if sub.Price <= 0 {
			continue
		}

		cur := sub.Currency
		if cur == "" {
			cur = "$"
		}

		stat, exists := statsMap[cur]
		if !exists {
			stat = &CurrencyStat{Currency: cur}
			statsMap[cur] = stat
		}

		stat.TotalPrice += sub.Price
		stat.Count++

		// 月/年成本折算：billing_cycle <= 0 且 != -1 时跳过折算
		if sub.BillingCycle > 0 {
			monthlyCost := sub.Price / (float64(sub.BillingCycle) / 30.0)
			yearlyCost := sub.Price / (float64(sub.BillingCycle) / yearDays)
			// 这里必须累加而不是覆盖，否则多条订阅时统计口径会错误
			stat.MonthlyCost += monthlyCost
			stat.YearlyCost += yearlyCost
		}
	}

	for _, stat := range statsMap {
		stat.MonthlyCost = math.Round(stat.MonthlyCost*100) / 100
		stat.YearlyCost = math.Round(stat.YearlyCost*100) / 100
	}

	// 将 map 转为 slice
	var currencyStats []CurrencyStat
	for _, stat := range statsMap {
		currencyStats = append(currencyStats, *stat)
	}

	api.RespondSuccess(c, gin.H{
		"total_count":    len(subs),
		"expiring_soon":  expiring,
		"expired":        expired,
		"expiring_count": len(expiring),
		"expired_count":  len(expired),
		"currency_stats": currencyStats,
	})
}
