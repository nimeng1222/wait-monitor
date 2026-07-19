package admin

import (
	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/database/auditlog"
	"github.com/wait/wait/database/clients"
	"github.com/wait/wait/database/dbcore"
	"github.com/wait/wait/database/models"
	"gorm.io/gorm"
)

func OrderWeight(c *gin.Context) {
	var req = make(map[string]int)
	if err := c.ShouldBindJSON(&req); err != nil {
		api.RespondError(c, 400, "Invalid or missing request body: "+err.Error())
		return
	}
	db := dbcore.GetDBInstance()
	// 用事务包裹批量更新（review-P2 #36）：原实现每条 UPDATE 独立无事务，
	// 中途失败会导致部分权重已写入、部分未变，节点顺序错乱。
	// 事务保证要么全部成功要么全部回滚。
	err := db.Transaction(func(tx *gorm.DB) error {
		for uuid, weight := range req {
			if e := tx.Model(&models.Client{}).Where("uuid = ?", uuid).Update("weight", weight).Error; e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		api.RespondError(c, 500, "Failed to update client weight: "+err.Error())
		return
	}
	// weight 在 clients 表的 30s TTL 缓存里（GetAllClientBasicInfoCached），
	// 排序调整需要立即生效，主动失效缓存。
	clients.InvalidateClientCache()
	requesterUUID := api.RequesterUUIDFromContext(c)
	if requesterUUID == "" {
		api.RespondError(c, 401, "Unauthorized")
		return
	}
	auditlog.Log(c.ClientIP(), requesterUUID, "order clients", "info")
	api.RespondSuccess(c, nil)
}
