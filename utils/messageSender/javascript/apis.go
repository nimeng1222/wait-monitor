package javascript

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/wait/wait/utils/httpguard"
)

const (
	maxResponseBodyBytes    = 10 * 1024 * 1024 // 10 MB
	maxJSRequestBodyBytes   = 1 << 20          // 1 MiB
	maxJSRequestHeaders     = 64
	maxJSRequestHeaderBytes = 16 << 10 // 16 KiB
)

func validateJSRequestBounds(body string, headers map[string]string) error {
	if len(body) > maxJSRequestBodyBytes {
		return fmt.Errorf("request body exceeds limit of %d bytes", maxJSRequestBodyBytes)
	}
	if len(headers) > maxJSRequestHeaders {
		return fmt.Errorf("request header count exceeds limit of %d", maxJSRequestHeaders)
	}
	totalHeaderBytes := 0
	for k, v := range headers {
		totalHeaderBytes += len(k) + len(v)
		if totalHeaderBytes > maxJSRequestHeaderBytes {
			return fmt.Errorf("request headers exceed limit of %d bytes", maxJSRequestHeaderBytes)
		}
	}
	return nil
}

var lookupHost = net.LookupHost

func readResponseBodyWithLimit(body io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		return io.ReadAll(body)
	}

	bodyBytes, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(bodyBytes)) > limit {
		return nil, fmt.Errorf("response body exceeds limit of %d bytes", limit)
	}
	return bodyBytes, nil
}

func isPrivateHost(host string) bool {
	ips, err := lookupHost(host)
	if err != nil {
		return true
	}
	for _, ipStr := range ips {
		ip := net.ParseIP(ipStr)
		if ip == nil {
			continue
		}
		if httpguard.IsForbiddenIP(ip) { // review-2026-10-24 S04
			return true
		}
	}
	return false
}

func validateURL(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return fmt.Errorf("invalid URL: %v", err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("only http and https schemes are allowed")
	}
	if parsed.Hostname() == "" || parsed.User != nil {
		return fmt.Errorf("URL must contain a host and must not contain credentials")
	}
	if isPrivateHost(parsed.Hostname()) {
		return fmt.Errorf("requests to private/internal addresses are not allowed")
	}
	return nil
}

func newSafeHTTPClient() *http.Client {
	// One policy for dial-time validation, HTTPS downgrade and credential
	// origin checks; avoid a weaker fork of the shared client. review-2026-10-24 S05
	return httpguard.NewCredentialClient(30 * time.Second)
}

// createFetchFunction 创建一个 fetch API 实现
func (j *JavaScriptSender) createFetchFunction() func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) < 1 {
			panic(j.vm.NewTypeError("fetch requires at least 1 argument"))
		}

		url := call.Argument(0).String()

		// 解析选项
		options := map[string]interface{}{
			"method":  "GET",
			"headers": make(map[string]string),
			"body":    "",
		}

		if len(call.Arguments) > 1 {
			optObj := call.Argument(1).ToObject(j.vm)
			if optObj != nil {
				if method := optObj.Get("method"); method != nil && !goja.IsUndefined(method) {
					options["method"] = method.String()
				}
				if headers := optObj.Get("headers"); headers != nil && !goja.IsUndefined(headers) {
					headersObj := headers.ToObject(j.vm)
					if headersObj != nil {
						headerMap := make(map[string]string)
						for _, key := range headersObj.Keys() {
							headerMap[key] = headersObj.Get(key).String()
						}
						options["headers"] = headerMap
					}
				}
				if body := optObj.Get("body"); body != nil && !goja.IsUndefined(body) {
					options["body"] = body.String()
				}
			}
		}

		vm := j.vm
		queue := j.scheduledCallbacks
		ctx := j.currentExecContext()
		slots := j.currentAsyncSlots()
		promise, resolve, reject := vm.NewPromise()
		method := options["method"].(string)
		requestBody := options["body"].(string)
		headers := options["headers"].(map[string]string)

		// review-2026-12-10: bound request body and header sizes before spawning goroutine.
		if err := validateJSRequestBounds(requestBody, headers); err != nil {
			_ = reject(vm.ToValue("fetch blocked: " + err.Error()))
			return vm.ToValue(promise)
		}

		// review-2026-11-30 P1-2: bound concurrent async operations and tie HTTP
		// requests to the active execution context so they cancel on timeout.
		if !tryAcquireAsyncSlot(slots) {
			_ = reject(vm.ToValue("fetch blocked: too many concurrent async operations"))
			return vm.ToValue(promise)
		}

		go func() {
			defer releaseAsyncSlot(slots)
			type fetchResult struct {
				statusCode int
				status     string
				headers    http.Header
				body       []byte
				err        error
			}
			result := fetchResult{}
			defer func() {
				if recovered := recover(); recovered != nil {
					result.err = fmt.Errorf("fetch panic: %v", recovered)
				}
				if ctx.Err() != nil {
					return
				}
				enqueueVMCallback(queue, func() error {
					if ctx.Err() != nil {
						return nil
					}
					if result.err != nil {
						return reject(vm.ToValue(result.err.Error()))
					}
					responseObj := vm.NewObject()
					_ = responseObj.Set("status", result.statusCode)
					_ = responseObj.Set("statusText", result.status)
					_ = responseObj.Set("ok", result.statusCode >= 200 && result.statusCode < 300)
					headersObj := vm.NewObject()
					for key, values := range result.headers {
						if len(values) > 0 {
							_ = headersObj.Set(key, values[0])
						}
					}
					_ = responseObj.Set("headers", headersObj)
					_ = responseObj.Set("text", func(goja.FunctionCall) goja.Value {
						textPromise, textResolve, _ := vm.NewPromise()
						_ = textResolve(vm.ToValue(string(result.body)))
						return vm.ToValue(textPromise)
					})
					_ = responseObj.Set("json", func(goja.FunctionCall) goja.Value {
						jsonPromise, jsonResolve, jsonReject := vm.NewPromise()
						var parsed interface{}
						if err := json.Unmarshal(result.body, &parsed); err != nil {
							_ = jsonReject(vm.ToValue(fmt.Sprintf("Failed to parse JSON: %v", err)))
						} else {
							_ = jsonResolve(vm.ToValue(parsed))
						}
						return vm.ToValue(jsonPromise)
					})
					return resolve(responseObj)
				})
			}()

			if err := validateURL(url); err != nil {
				result.err = fmt.Errorf("fetch blocked: %w", err)
				return
			}
			var body io.Reader
			if requestBody != "" {
				body = strings.NewReader(requestBody)
			}
			req, err := http.NewRequestWithContext(ctx, method, url, body)
			if err != nil {
				result.err = fmt.Errorf("failed to create request: %w", err)
				return
			}
			for key, value := range headers {
				req.Header.Set(key, value)
			}
			resp, err := newSafeHTTPClient().Do(req)
			if err != nil {
				result.err = fmt.Errorf("fetch failed: %w", err)
				return
			}
			defer resp.Body.Close()
			result.statusCode = resp.StatusCode
			result.status = resp.Status
			result.headers = resp.Header.Clone()
			result.body, err = readResponseBodyWithLimit(resp.Body, maxResponseBodyBytes)
			if err != nil {
				result.err = fmt.Errorf("failed to read response: %w", err)
			}
		}()

		return vm.ToValue(promise)
	}
}

// createXHRConstructor 创建一个 XMLHttpRequest 构造函数
func (j *JavaScriptSender) createXHRConstructor() func(goja.ConstructorCall) *goja.Object {
	return func(call goja.ConstructorCall) *goja.Object {
		xhr := call.This

		// 内部状态
		var method, url string
		var headers = make(map[string]string)
		var requestBody string
		var async = true

		// readyState
		xhr.Set("readyState", 0)
		xhr.Set("status", 0)
		xhr.Set("statusText", "")
		xhr.Set("responseText", "")
		xhr.Set("response", "")

		// 事件处理器
		xhr.Set("onreadystatechange", goja.Null())
		xhr.Set("onload", goja.Null())
		xhr.Set("onerror", goja.Null())

		// open 方法
		xhr.Set("open", func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) < 2 {
				panic(j.vm.NewTypeError("open requires at least 2 arguments"))
			}
			method = call.Argument(0).String()
			url = call.Argument(1).String()
			if len(call.Arguments) > 2 {
				async = call.Argument(2).ToBoolean()
			}
			xhr.Set("readyState", 1)
			j.callHandler(xhr, "onreadystatechange")
			return goja.Undefined()
		})

		// setRequestHeader 方法
		xhr.Set("setRequestHeader", func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) < 2 {
				panic(j.vm.NewTypeError("setRequestHeader requires 2 arguments"))
			}
			key := call.Argument(0).String()
			value := call.Argument(1).String()
			headers[key] = value
			return goja.Undefined()
		})

		// send 方法
		xhr.Set("send", func(call goja.FunctionCall) goja.Value {
			if len(call.Arguments) > 0 && !goja.IsUndefined(call.Argument(0)) && !goja.IsNull(call.Argument(0)) {
				requestBody = call.Argument(0).String()
			}

			type xhrResult struct {
				statusCode int
				status     string
				body       []byte
				err        error
			}
			requestMethod := method
			requestURL := url
			requestBodyCopy := requestBody
			requestHeaders := make(map[string]string, len(headers))
			for key, value := range headers {
				requestHeaders[key] = value
			}
			ctx := j.currentExecContext()
			performRequest := func(reqCtx context.Context) xhrResult {
				if err := validateJSRequestBounds(requestBodyCopy, requestHeaders); err != nil {
					return xhrResult{err: err}
				}
				if err := validateURL(requestURL); err != nil {
					return xhrResult{err: err}
				}
				var body io.Reader
				if requestBodyCopy != "" {
					body = bytes.NewReader([]byte(requestBodyCopy))
				}
				req, err := http.NewRequestWithContext(reqCtx, requestMethod, requestURL, body)
				if err != nil {
					return xhrResult{err: err}
				}
				for key, value := range requestHeaders {
					req.Header.Set(key, value)
				}
				resp, err := newSafeHTTPClient().Do(req)
				if err != nil {
					return xhrResult{err: err}
				}
				defer resp.Body.Close()
				bodyBytes, err := readResponseBodyWithLimit(resp.Body, maxResponseBodyBytes)
				return xhrResult{statusCode: resp.StatusCode, status: resp.Status, body: bodyBytes, err: err}
			}
			applyResult := func(result xhrResult) error {
				_ = xhr.Set("readyState", 3)
				j.callHandler(xhr, "onreadystatechange")
				_ = xhr.Set("readyState", 4)
				_ = xhr.Set("status", result.statusCode)
				if result.err != nil {
					_ = xhr.Set("statusText", result.err.Error())
					j.callHandler(xhr, "onerror")
					j.callHandler(xhr, "onreadystatechange")
					return nil
				}
				_ = xhr.Set("statusText", result.status)
				_ = xhr.Set("responseText", string(result.body))
				_ = xhr.Set("response", string(result.body))
				j.callHandler(xhr, "onreadystatechange")
				j.callHandler(xhr, "onload")
				return nil
			}

			_ = xhr.Set("readyState", 2)
			j.callHandler(xhr, "onreadystatechange")
			if async {
				queue := j.scheduledCallbacks
				slots := j.currentAsyncSlots()
				// review-2026-11-30 P1-2: bound concurrent async XHR operations.
				if !tryAcquireAsyncSlot(slots) {
					_ = applyResult(xhrResult{err: errors.New("too many concurrent async operations")})
					return goja.Undefined()
				}
				go func() {
					defer releaseAsyncSlot(slots)
					result := performRequest(ctx)
					if ctx.Err() != nil {
						return
					}
					enqueueVMCallback(queue, func() error {
						if ctx.Err() != nil {
							return nil
						}
						return applyResult(result)
					})
				}()
			} else {
				// review-2026-12-10: acquire asyncSlots for synchronous XHR too.
				slots := j.currentAsyncSlots()
				if !tryAcquireAsyncSlot(slots) {
					_ = applyResult(xhrResult{err: errors.New("too many concurrent async operations")})
					return goja.Undefined()
				}
				defer releaseAsyncSlot(slots)
				_ = applyResult(performRequest(ctx))
			}

			return goja.Undefined()
		})

		// getAllResponseHeaders 方法
		xhr.Set("getAllResponseHeaders", func(call goja.FunctionCall) goja.Value {
			return j.vm.ToValue("")
		})

		// getResponseHeader 方法
		xhr.Set("getResponseHeader", func(call goja.FunctionCall) goja.Value {
			return goja.Null()
		})

		return nil
	}
}

// callHandler 调用事件处理器
func (j *JavaScriptSender) callHandler(obj *goja.Object, handlerName string) {
	handler := obj.Get(handlerName)
	if handler != nil && !goja.IsUndefined(handler) && !goja.IsNull(handler) {
		if fn, ok := goja.AssertFunction(handler); ok {
			fn(obj)
		}
	}
}
