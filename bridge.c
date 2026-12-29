#include "_cgo_export.h"

// The host and this plugin each contain a Go runtime. On Intel macOS, both keep
// the current goroutine in the same fixed thread slot (cmd/link,
// computeTLSOffset), so a runtime entered from the other one would run on its
// goroutine and corrupt its memory. Every call between them therefore installs
// the goroutine that the entered runtime last had on this thread, or none, and
// then restores the caller's. Other platforms give each runtime its own slot.
#if defined(__APPLE__) && defined(__x86_64__)
static __thread void *host_g, *plugin_g;

static void *swap_g(void *next) {
  void *previous;
  __asm__ volatile("movq %%gs:0x30, %0\n\tmovq %1, %%gs:0x30"
                   : "=&r"(previous)
                   : "r"(next)
                   : "memory");
  return previous;
}
#define ENTER(own) void *caller_g = swap_g(own)
#define LEAVE(own) own = swap_g(caller_g)
#else
#define ENTER(own)
#define LEAVE(own)
#endif

static const host_api *host;

int host_call(char *method, uint8_t *data, size_t size, buffer *out) {
  ENTER(host_g);
  int code = host->call(host->ctx, method, data, size, out);
  LEAVE(host_g);
  return code;
}

void host_release(buffer b) {
  if (!b.ptr)
    return;
  ENTER(host_g);
  host->release(b.ptr, b.len);
  LEAVE(host_g);
}

static int plugin_call(const char *method, const uint8_t *data, size_t size,
                       buffer *out) {
  ENTER(plugin_g);
  int code = dispatch((char *)method, (uint8_t *)data, size, out);
  LEAVE(plugin_g);
  return code;
}

static void plugin_release(void *p, size_t size) {
  (void)size;
  free(p);
}

static void plugin_shutdown(void) {
  ENTER(plugin_g);
  shutdownPlugin();
  LEAVE(plugin_g);
}

#ifdef _WIN32
__declspec(dllexport)
#else
__attribute__((visibility("default")))
#endif
int cliproxy_plugin_init(const host_api *h, plugin_api *p) {
  if (!h || !p || h->version != 1)
    return 1;
  host = h;
  p->version = 1;
  p->call = plugin_call;
  p->release = plugin_release;
  p->shutdown = plugin_shutdown;
  return 0;
}
