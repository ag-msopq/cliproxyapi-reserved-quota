#pragma once

#include <stdint.h>
#include <stdlib.h>

// CLIProxyAPI plugin ABI v1.
typedef struct {
  void *ptr;
  size_t len;
} buffer;
typedef struct {
  uint32_t version;
  void *ctx;
  int (*call)(void *, const char *, const uint8_t *, size_t, buffer *);
  void (*release)(void *, size_t);
} host_api;
typedef struct {
  uint32_t version;
  int (*call)(const char *, const uint8_t *, size_t, buffer *);
  void (*release)(void *, size_t);
  void (*shutdown)(void);
} plugin_api;

int host_call(char *method, uint8_t *data, size_t size, buffer *out);
void host_release(buffer b);
