package rpc

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// MaxBatchSize 是单次 JSON-RPC 批量请求允许携带的最大子请求数。
// 前端最大的一次批量调用只有个位数子请求，20 留了充裕余量。
// 上限的意义：publicReadLimiter 按「每个 HTTP 请求」计数，所以批量长度就是
// 限流的放大系数——60 次/分钟 × 20 = 每 IP 最多 1200 次处理器调用/分钟，有界。
const MaxBatchSize = 20

// ParseRequest 解析单个 JSON-RPC 请求。返回请求与错误（解析层面）。
func ParseRequest(data []byte) (*JsonRpcRequest, *JsonRpcError) {
	requests, err := ParseRequests(data)
	if err != nil {
		return nil, err
	}
	if len(requests) == 0 {
		return nil, &JsonRpcError{Code: InvalidRequest, Message: "no requests found"}
	}
	return requests[0], nil
}

// ParseRequests 解析单个或批量 JSON-RPC 请求。返回请求切片与错误（解析层面），
// 若是批量空数组则返回 InvalidRequest 错误（协议要求）。
func ParseRequests(data []byte) ([]*JsonRpcRequest, *JsonRpcError) {
	data = bytes.TrimSpace(data)
	if len(data) == 0 {
		return nil, &JsonRpcError{Code: ParseError, Message: "empty body"}
	}
	first := data[0]
	if first == '{' { // 单个
		var r JsonRpcRequest
		if err := json.Unmarshal(data, &r); err != nil {
			return nil, &JsonRpcError{Code: ParseError, Message: "invalid json", Data: err.Error()}
		}
		if e := r.Validate(); e != nil {
			return nil, e
		}
		return []*JsonRpcRequest{&r}, nil
	}
	if first == '[' { // 批量
		var arr []JsonRpcRequest
		if err := json.Unmarshal(data, &arr); err != nil {
			return nil, &JsonRpcError{Code: ParseError, Message: "invalid json", Data: err.Error()}
		}
		if len(arr) == 0 {
			return nil, &JsonRpcError{Code: InvalidRequest, Message: "empty batch"}
		}
		// 批量长度必须有上限：/api/rpc2 是未认证端点，限流器按「每个 HTTP 请求」
		// 计数，1MB body 能塞下上万个最小 JSON-RPC 对象，等于把一次被限流的请求
		// 放大成上万次处理器调用（在 MaxOpenConns(1) 的 SQLite 上尤其致命）。
		// review-2026-07-26 P0-3
		if len(arr) > MaxBatchSize {
			return nil, &JsonRpcError{
				Code:    InvalidRequest,
				Message: "batch too large",
				Data:    fmt.Sprintf("batch size %d exceeds limit %d", len(arr), MaxBatchSize),
			}
		}
		res := make([]*JsonRpcRequest, 0, len(arr))
		for i := range arr {
			rr := arr[i]
			if e := rr.Validate(); e != nil {
				return nil, e
			}
			res = append(res, &rr)
		}
		return res, nil
	}
	return nil, &JsonRpcError{Code: ParseError, Message: "invalid json: not object/array"}
}
