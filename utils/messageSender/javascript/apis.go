package javascript

import (
	"bytes"
	"encoding/json"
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

const maxResponseBodyBytes = 10 * 1024 * 1024 // 10 MB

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
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return true
		}
		if ip.Equal(net.IPv4(169, 254, 169, 254)) {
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
	if isPrivateHost(parsed.Hostname()) {
		return fmt.Errorf("requests to private/internal addresses are not allowed")
	}
	return nil
}

func newSafeHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			// 连接时按已校验 IP 拨号，消除 validateURL 预检与实际连接之间的
			// DNS-rebinding 窗口（review-fix S-M8）。
			DialContext:       httpguard.PublicOnlyDialContext,
			DisableKeepAlives: true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return fmt.Errorf("too many redirects")
			}
			if req.URL.Scheme != "http" && req.URL.Scheme != "https" {
				return fmt.Errorf("redirect to non-http(s) scheme is not allowed")
			}
			if isPrivateHost(req.URL.Hostname()) {
				return fmt.Errorf("redirect to private/internal address is not allowed")
			}
			return nil
		},
	}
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

		// 创建 Promise
		promise, resolve, reject := j.vm.NewPromise()

		go func() {
			defer func() {
				if r := recover(); r != nil {
					reject(j.vm.ToValue(fmt.Sprintf("fetch panic: %v", r)))
				}
			}()

			if err := validateURL(url); err != nil {
				reject(j.vm.ToValue(fmt.Sprintf("Fetch blocked: %v", err)))
				return
			}

			// 创建 HTTP 请求
			method := options["method"].(string)
			var body io.Reader
			if options["body"].(string) != "" {
				body = strings.NewReader(options["body"].(string))
			}

			req, err := http.NewRequest(method, url, body)
			if err != nil {
				reject(j.vm.ToValue(fmt.Sprintf("Failed to create request: %v", err)))
				return
			}

			// 设置请求头
			headers := options["headers"].(map[string]string)
			for key, value := range headers {
				req.Header.Set(key, value)
			}

			// 发送请求
			client := newSafeHTTPClient()
			resp, err := client.Do(req)
			if err != nil {
				reject(j.vm.ToValue(fmt.Sprintf("Fetch failed: %v", err)))
				return
			}
			defer resp.Body.Close()

			// 读取响应体
			bodyBytes, err := readResponseBodyWithLimit(resp.Body, maxResponseBodyBytes)
			if err != nil {
				reject(j.vm.ToValue(fmt.Sprintf("Failed to read response: %v", err)))
				return
			}

			// 创建响应对象
			responseObj := j.vm.NewObject()
			responseObj.Set("status", resp.StatusCode)
			responseObj.Set("statusText", resp.Status)
			responseObj.Set("ok", resp.StatusCode >= 200 && resp.StatusCode < 300)

			// 响应头
			headersObj := j.vm.NewObject()
			for key, values := range resp.Header {
				if len(values) > 0 {
					headersObj.Set(key, values[0])
				}
			}
			responseObj.Set("headers", headersObj)

			// text() 方法
			responseObj.Set("text", func(goja.FunctionCall) goja.Value {
				textPromise, textResolve, _ := j.vm.NewPromise()
				textResolve(j.vm.ToValue(string(bodyBytes)))
				return j.vm.ToValue(textPromise)
			})

			// json() 方法
			responseObj.Set("json", func(goja.FunctionCall) goja.Value {
				jsonPromise, jsonResolve, jsonReject := j.vm.NewPromise()
				var result interface{}
				if err := json.Unmarshal(bodyBytes, &result); err != nil {
					jsonReject(j.vm.ToValue(fmt.Sprintf("Failed to parse JSON: %v", err)))
				} else {
					jsonResolve(j.vm.ToValue(result))
				}
				return j.vm.ToValue(jsonPromise)
			})

			resolve(responseObj)
		}()

		return j.vm.ToValue(promise)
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

			sendFunc := func() {
				defer func() {
					if r := recover(); r != nil {
						xhr.Set("readyState", 4)
						xhr.Set("status", 0)
						xhr.Set("statusText", fmt.Sprintf("Error: %v", r))
						j.callHandler(xhr, "onerror")
						j.callHandler(xhr, "onreadystatechange")
					}
				}()

				if err := validateURL(url); err != nil {
					xhr.Set("readyState", 4)
					xhr.Set("status", 0)
					xhr.Set("statusText", err.Error())
					j.callHandler(xhr, "onerror")
					j.callHandler(xhr, "onreadystatechange")
					return
				}

				// 创建请求
				var body io.Reader
				if requestBody != "" {
					body = bytes.NewReader([]byte(requestBody))
				}

				req, err := http.NewRequest(method, url, body)
				if err != nil {
					xhr.Set("readyState", 4)
					xhr.Set("status", 0)
					xhr.Set("statusText", err.Error())
					j.callHandler(xhr, "onerror")
					j.callHandler(xhr, "onreadystatechange")
					return
				}

				// 设置请求头
				for key, value := range headers {
					req.Header.Set(key, value)
				}

				// 发送请求
				xhr.Set("readyState", 2)
				j.callHandler(xhr, "onreadystatechange")

				client := newSafeHTTPClient()
				resp, err := client.Do(req)
				if err != nil {
					xhr.Set("readyState", 4)
					xhr.Set("status", 0)
					xhr.Set("statusText", err.Error())
					j.callHandler(xhr, "onerror")
					j.callHandler(xhr, "onreadystatechange")
					return
				}
				defer resp.Body.Close()

				// 读取响应
				xhr.Set("readyState", 3)
				j.callHandler(xhr, "onreadystatechange")

				bodyBytes, err := readResponseBodyWithLimit(resp.Body, maxResponseBodyBytes)
				if err != nil {
					xhr.Set("readyState", 4)
					xhr.Set("status", resp.StatusCode)
					xhr.Set("statusText", err.Error())
					j.callHandler(xhr, "onerror")
					j.callHandler(xhr, "onreadystatechange")
					return
				}

				// 完成
				xhr.Set("readyState", 4)
				xhr.Set("status", resp.StatusCode)
				xhr.Set("statusText", resp.Status)
				xhr.Set("responseText", string(bodyBytes))
				xhr.Set("response", string(bodyBytes))
				j.callHandler(xhr, "onreadystatechange")
				j.callHandler(xhr, "onload")
			}

			if async {
				go sendFunc()
			} else {
				sendFunc()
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
