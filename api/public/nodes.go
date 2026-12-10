package public

import (
	"github.com/gin-gonic/gin"
	"github.com/wait/wait/api"
	"github.com/wait/wait/api/publicnode"
	"github.com/wait/wait/database/clients"
)

func GetNodesInformation(c *gin.Context) {
	// review-2026-12-10: read from TTL-cached client basic info instead of full table scan per request.
	clientList, err := clients.GetAllClientBasicInfoCached()
	if err != nil {
		api.RespondErrorInternal(c, 500, "Failed to retrieve client information", err)
		return
	}
	canViewHiddenClients := requesterCanViewHiddenClients(c)

	// 过滤掉 Hidden 的客户端，并通过白名单 DTO 决定公开字段。
	// 敏感字段（name/ipv4/ipv6/remark/token/version）不在 DTO 上，
	// models.Client 新增字段默认不会进入公开响应。
	nodes := make([]publicnode.Node, 0, len(clientList))
	for _, client := range clientList {
		if client.Hidden && !canViewHiddenClients { // 不返回 Hidden 客户端
			continue
		}
		nodes = append(nodes, publicnode.FromClient(client))
	}

	api.RespondSuccess(c, nodes)
}
