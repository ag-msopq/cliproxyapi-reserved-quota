package main

// #include "bridge.h"
import "C"
import (
	"encoding/json"
	"fmt"
	"unsafe"
)

var app plugin

//export dispatch
func dispatch(method *C.char, data *C.uint8_t, size C.size_t, out *C.buffer) C.int {
	if method == nil || out == nil || size > 1<<30 || (size != 0 && data == nil) {
		return 1
	}
	result, err := app.handle(C.GoString(method), C.GoBytes(unsafe.Pointer(data), C.int(size)))
	reply := map[string]any{"ok": err == nil}
	if err != nil {
		reply["error"] = map[string]string{"code": "reserved_quota_error", "message": err.Error()}
	} else {
		reply["result"] = result
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		return 1
	}
	out.ptr = C.CBytes(raw)
	out.len = C.size_t(len(raw))
	return 0
}

//export shutdownPlugin
func shutdownPlugin() { app.stop() }

func hostCall(method string, input any, output any) error {
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	m := C.CString(method)
	defer C.free(unsafe.Pointer(m))
	p := C.CBytes(data)
	defer C.free(p)
	var out C.buffer
	code := C.host_call(m, (*C.uint8_t)(p), C.size_t(len(data)), &out)
	defer func() { C.host_release(out) }()
	var env struct {
		OK     bool
		Result json.RawMessage
	}
	if code != 0 || out.ptr == nil || out.len > 1<<30 || json.Unmarshal(C.GoBytes(out.ptr, C.int(out.len)), &env) != nil || !env.OK {
		return fmt.Errorf("%s unavailable", method)
	}
	return json.Unmarshal(env.Result, output)
}
