package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct {
	void* ptr;
	size_t len;
} cliproxy_buffer;

typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);

typedef struct {
	uint32_t abi_version;
	void* host_ctx;
	cliproxy_host_call_fn call;
	cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;

typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);

typedef struct {
	uint32_t abi_version;
	cliproxy_plugin_call_fn call;
	cliproxy_plugin_free_fn free_buffer;
	cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;

extern int cliproxyPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void cliproxyPluginFree(void*, size_t);
extern void cliproxyPluginShutdown(void);

static cliproxy_host_api stored_host;
static int stored_host_valid = 0;

static int store_host_api(const cliproxy_host_api* host, uint32_t abi_version) {
	if (host == NULL || host->abi_version != abi_version || host->call == NULL || host->free_buffer == NULL) {
		return 0;
	}
	stored_host = *host;
	stored_host_valid = 1;
	return 1;
}

static int call_host_api(const char* method, const uint8_t* request, size_t request_len, cliproxy_buffer* response) {
	if (!stored_host_valid || stored_host.call == NULL) {
		return 1;
	}
	return stored_host.call(stored_host.host_ctx, method, request, request_len, response);
}

static void free_host_buffer(void* ptr, size_t len) {
	if (stored_host_valid && stored_host.free_buffer != NULL && ptr != NULL) {
		stored_host.free_buffer(ptr, len);
	}
}

static void set_plugin_api(cliproxy_plugin_api* plugin, uint32_t abi_version) {
	plugin->abi_version = abi_version;
	plugin->call = cliproxyPluginCall;
	plugin->free_buffer = cliproxyPluginFree;
	plugin->shutdown = cliproxyPluginShutdown;
}
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"unsafe"
)

const maxBuffer = 256 << 20

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.cliproxy_host_api, plugin *C.cliproxy_plugin_api) (rc C.int) {
	defer func() {
		if v := recover(); v != nil {
			activeRuntime.notePanic("init", v)
			rc = 1
		}
	}()
	if host == nil || plugin == nil {
		return 1
	}
	if C.store_host_api(host, C.uint32_t(abiVersion)) == 0 {
		return 1
	}
	activeRuntime.host = cgoHost{}
	C.set_plugin_api(plugin, C.uint32_t(abiVersion))
	return 0
}

//export cliproxyPluginCall
func cliproxyPluginCall(method *C.char, request *C.uint8_t, requestLen C.size_t, response *C.cliproxy_buffer) (rc C.int) {
	defer func() {
		if v := recover(); v != nil {
			activeRuntime.notePanic("call", v)
			rc = 1
		}
	}()
	if response == nil {
		return 1
	}
	response.ptr, response.len = nil, 0
	if method == nil || (requestLen > 0 && request == nil) || uint64(requestLen) > maxBuffer {
		writeBuffer(response, errorEnvelope("invalid_request", "invalid call arguments"))
		return 1
	}
	var req []byte
	if requestLen > 0 {
		req = C.GoBytes(unsafe.Pointer(request), C.int(requestLen))
	}
	out := activeRuntime.handleMethod(C.GoString(method), req)
	if !writeBuffer(response, out) {
		return 1
	}
	return 0
}

//export cliproxyPluginFree
func cliproxyPluginFree(ptr unsafe.Pointer, _ C.size_t) {
	if ptr != nil {
		C.free(ptr)
	}
}

//export cliproxyPluginShutdown
func cliproxyPluginShutdown() {
	defer func() {
		if v := recover(); v != nil {
			activeRuntime.notePanic("shutdown", v)
		}
	}()
	activeRuntime.shutdown()
}

func writeBuffer(response *C.cliproxy_buffer, raw []byte) bool {
	if response == nil || len(raw) == 0 {
		return false
	}
	ptr := C.CBytes(raw)
	if ptr == nil {
		return false
	}
	response.ptr = ptr
	response.len = C.size_t(len(raw))
	return true
}

// cgoHost implements hostClient on top of the host callback table.
type cgoHost struct{}

func callHost(method string, payload any) (json.RawMessage, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("encode %s: %w", method, err)
	}
	cMethod := C.CString(method)
	defer C.free(unsafe.Pointer(cMethod))
	var reqPtr *C.uint8_t
	if len(raw) > 0 {
		p := C.CBytes(raw)
		if p == nil {
			return nil, errors.New("allocation failed")
		}
		defer C.free(p)
		reqPtr = (*C.uint8_t)(p)
	}
	var resp C.cliproxy_buffer
	code := C.call_host_api(cMethod, reqPtr, C.size_t(len(raw)), &resp)
	if resp.ptr != nil {
		defer C.free_host_buffer(resp.ptr, resp.len)
	}
	if resp.ptr == nil || resp.len == 0 {
		return nil, fmt.Errorf("%s: empty host response (code %d)", method, int(code))
	}
	if uint64(resp.len) > maxBuffer {
		return nil, fmt.Errorf("%s: host response too large", method)
	}
	body := C.GoBytes(resp.ptr, C.int(resp.len))
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("%s: decode envelope", method)
	}
	if !env.OK {
		if env.Error != nil {
			return nil, fmt.Errorf("%s: %s", method, env.Error.Code)
		}
		return nil, fmt.Errorf("%s failed", method)
	}
	if code != 0 {
		return nil, fmt.Errorf("%s: host returned code %d", method, int(code))
	}
	return env.Result, nil
}

func (cgoHost) listAuth() ([]hostAuthFileEntry, error) {
	raw, err := callHost(methodHostAuthList, map[string]any{})
	if err != nil {
		return nil, err
	}
	var resp hostAuthListResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, errors.New("decode auth list")
	}
	return resp.Files, nil
}

func (cgoHost) getAuthJSON(authIndex string) (json.RawMessage, error) {
	raw, err := callHost(methodHostAuthGet, hostAuthGetRequest{AuthIndex: authIndex})
	if err != nil {
		return nil, err
	}
	var resp hostAuthGetResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil, errors.New("decode auth get")
	}
	return resp.JSON, nil
}

func (cgoHost) doHTTP(req hostHTTPRequest) (hostHTTPResponse, error) {
	raw, err := callHost(methodHostHTTPDo, req)
	if err != nil {
		return hostHTTPResponse{}, err
	}
	var resp hostHTTPResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return hostHTTPResponse{}, errors.New("decode http response")
	}
	return resp, nil
}

func (cgoHost) log(level, message string, fields map[string]any) {
	_, _ = callHost(methodHostLog, hostLogRequest{Level: level, Message: message, Fields: fields})
}
