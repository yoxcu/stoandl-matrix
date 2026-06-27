#include <pebble.h>
#include <string.h>

// AppMessage protocol shared with media_preview.go.
#define KEY_TYPE 0
#define KEY_WIDTH 1
#define KEY_HEIGHT 2
#define KEY_STRIDE 3
#define KEY_TOTAL 4
#define KEY_OFFSET 5
#define KEY_DATA 6
#define KEY_COLOR 7
#define KEY_SCALE 8

#define MSG_META 1
#define MSG_CHUNK 2
#define MSG_DONE 3
#define MSG_READY 4
#define MSG_ERROR 5
#define MSG_QUERY 6

#if PBL_PLATFORM_EMERY
#define MAX_W 200
#define MAX_H 228
#elif PBL_PLATFORM_CHALK
#define MAX_W 180
#define MAX_H 180
#else
#define MAX_W 144
#define MAX_H 168
#endif

#define MAX_MONO_BYTES (((MAX_W * MAX_H) + 7) / 8)
#define MAX_COLOR_BYTES (MAX_W * MAX_H)

static Window *s_window;
static Layer *s_canvas;
static TextLayer *s_status;

#if PBL_IF_COLOR_ELSE(1, 0)
static uint8_t s_bitmap[MAX_COLOR_BYTES];
#else
static uint8_t s_bitmap[MAX_MONO_BYTES];
#endif

static uint16_t s_width;
static uint16_t s_height;
static uint16_t s_stride;
static uint16_t s_received_chunks;
static uint16_t s_total_chunks;
static uint8_t s_scale;
static bool s_has_image;
static bool s_is_color;

static void set_status(const char *text, bool visible) {
  if (!s_status) {
    return;
  }
  text_layer_set_text(s_status, text);
  layer_set_hidden(text_layer_get_layer(s_status), !visible);
}

static void send_ready(void) {
  DictionaryIterator *iter;
  if (app_message_outbox_begin(&iter) != APP_MSG_OK) {
    return;
  }

  GSize size = GSize(MAX_W, MAX_H);
  if (s_window) {
    Layer *root = window_get_root_layer(s_window);
    if (root) {
      size = layer_get_bounds(root).size;
    }
  }

  dict_write_uint8(iter, KEY_TYPE, MSG_READY);
  dict_write_uint16(iter, KEY_WIDTH, size.w);
  dict_write_uint16(iter, KEY_HEIGHT, size.h);
  dict_write_uint8(iter, KEY_COLOR, PBL_IF_COLOR_ELSE(1, 0));
  app_message_outbox_send();
}

static uint16_t tuple_u16(DictionaryIterator *iter, uint32_t key) {
  Tuple *t = dict_find(iter, key);
  if (!t) {
    return 0;
  }
  return t->value->uint16;
}

static uint8_t tuple_u8(DictionaryIterator *iter, uint32_t key) {
  Tuple *t = dict_find(iter, key);
  if (!t) {
    return 0;
  }
  return t->value->uint8;
}

static void draw_mono_preview(GContext *ctx, int x0, int y0) {
  graphics_context_set_stroke_color(ctx, GColorBlack);
  graphics_context_set_fill_color(ctx, GColorBlack);
  for (uint16_t y = 0; y < s_height; y++) {
    const uint8_t *row = &s_bitmap[y * s_stride];
    for (uint16_t x = 0; x < s_width; x++) {
      if (row[x / 8] & (1 << (7 - (x & 7)))) {
        if (s_scale == 1) {
          graphics_draw_pixel(ctx, GPoint(x0 + x, y0 + y));
        } else {
          graphics_fill_rect(ctx, GRect(x0 + x * s_scale, y0 + y * s_scale,
                                        s_scale, s_scale), 0, GCornerNone);
        }
      }
    }
  }
}

static void draw_color_preview(GContext *ctx, int x0, int y0) {
#if PBL_IF_COLOR_ELSE(1, 0)
  for (uint16_t y = 0; y < s_height; y++) {
    const uint8_t *row = &s_bitmap[y * s_stride];
    for (uint16_t x = 0; x < s_width; x++) {
      GColor color = (GColor){.argb = row[x]};
      if (s_scale == 1) {
        graphics_context_set_stroke_color(ctx, color);
        graphics_draw_pixel(ctx, GPoint(x0 + x, y0 + y));
      } else {
        graphics_context_set_fill_color(ctx, color);
        graphics_fill_rect(ctx, GRect(x0 + x * s_scale, y0 + y * s_scale,
                                      s_scale, s_scale), 0, GCornerNone);
      }
    }
  }
#endif
}

static void draw_preview(Layer *layer, GContext *ctx) {
  GRect bounds = layer_get_bounds(layer);
  graphics_context_set_fill_color(ctx, GColorWhite);
  graphics_fill_rect(ctx, bounds, 0, GCornerNone);

  if (!s_has_image || s_width == 0 || s_height == 0 || s_stride == 0) {
    return;
  }

  int x0 = (bounds.size.w - s_width * s_scale) / 2;
  int y0 = (bounds.size.h - s_height * s_scale) / 2;
  if (s_is_color) {
    draw_color_preview(ctx, x0, y0);
  } else {
    draw_mono_preview(ctx, x0, y0);
  }
}

static void reset_image(void) {
  s_width = 0;
  s_height = 0;
  s_stride = 0;
  s_received_chunks = 0;
  s_total_chunks = 0;
  s_scale = 1;
  s_has_image = false;
  s_is_color = false;
  memset(s_bitmap, 0, sizeof(s_bitmap));
  if (s_canvas) {
    layer_mark_dirty(s_canvas);
  }
}

static void handle_meta(DictionaryIterator *iter) {
  uint16_t width = tuple_u16(iter, KEY_WIDTH);
  uint16_t height = tuple_u16(iter, KEY_HEIGHT);
  uint16_t stride = tuple_u16(iter, KEY_STRIDE);
  uint16_t total = tuple_u16(iter, KEY_TOTAL);
  bool is_color = tuple_u8(iter, KEY_COLOR) != 0;
  uint8_t scale = tuple_u8(iter, KEY_SCALE);
  if (scale == 0) {
    scale = 1;
  }
  uint16_t min_stride = is_color ? width : ((width + 7) / 8);
  uint32_t image_size = (uint32_t)stride * height;
  uint32_t display_width = (uint32_t)width * scale;
  uint32_t display_height = (uint32_t)height * scale;

  if (width == 0 || height == 0 || width > MAX_W || height > MAX_H ||
      scale > 2 || display_width > MAX_W || display_height > MAX_H ||
      stride < min_stride || image_size > sizeof(s_bitmap) ||
      (is_color && !PBL_IF_COLOR_ELSE(true, false))) {
    reset_image();
    set_status("Bad image", true);
    return;
  }

  memset(s_bitmap, 0, sizeof(s_bitmap));
  s_width = width;
  s_height = height;
  s_stride = stride;
  s_total_chunks = total;
  s_received_chunks = 0;
  s_scale = scale;
  s_has_image = true;
  s_is_color = is_color;
  set_status("Receiving...", true);
  if (s_canvas) {
    layer_mark_dirty(s_canvas);
  }
}

static void handle_chunk(DictionaryIterator *iter) {
  Tuple *data = dict_find(iter, KEY_DATA);
  uint16_t offset = tuple_u16(iter, KEY_OFFSET);
  uint32_t image_size = (uint32_t)s_stride * s_height;

  if (!s_has_image || !data || data->length == 0 || offset >= image_size) {
    return;
  }
  uint16_t len = data->length;
  if ((uint32_t)offset + len > image_size) {
    len = image_size - offset;
  }
  memcpy(&s_bitmap[offset], data->value->data, len);
  s_received_chunks++;

  static char status[32];
  if (s_total_chunks > 0) {
    snprintf(status, sizeof(status), "%u/%u", s_received_chunks, s_total_chunks);
    set_status(status, true);
  }
  if (s_canvas) {
    layer_mark_dirty(s_canvas);
  }
}

static void inbox_received(DictionaryIterator *iter, void *ctx) {
  Tuple *type = dict_find(iter, KEY_TYPE);
  if (!type) {
    return;
  }

  switch (type->value->uint8) {
    case MSG_META:
      handle_meta(iter);
      break;
    case MSG_CHUNK:
      handle_chunk(iter);
      break;
    case MSG_DONE:
      set_status("", false);
      if (s_canvas) {
        layer_mark_dirty(s_canvas);
      }
      break;
    case MSG_ERROR:
      reset_image();
      set_status("Preview failed", true);
      break;
    case MSG_QUERY:
      send_ready();
      break;
  }
}

static void inbox_dropped(AppMessageResult reason, void *ctx) {
  set_status("Transfer dropped", true);
}

static void focus_handler(bool in_focus) {
  if (in_focus) {
    send_ready();
  }
}

static void win_load(Window *w) {
  Layer *root = window_get_root_layer(w);
  GRect b = layer_get_bounds(root);

  s_canvas = layer_create(b);
  layer_set_update_proc(s_canvas, draw_preview);
  layer_add_child(root, s_canvas);

  s_status = text_layer_create(GRect(0, b.size.h / 2 - 18, b.size.w, 36));
  text_layer_set_background_color(s_status, GColorWhite);
  text_layer_set_text_color(s_status, GColorBlack);
  text_layer_set_text_alignment(s_status, GTextAlignmentCenter);
  text_layer_set_font(s_status, fonts_get_system_font(FONT_KEY_GOTHIC_24_BOLD));
  set_status("Waiting for image...", true);
  layer_add_child(root, text_layer_get_layer(s_status));
}

static void win_unload(Window *w) {
  text_layer_destroy(s_status);
  layer_destroy(s_canvas);
}

static void init(void) {
  app_message_register_inbox_received(inbox_received);
  app_message_register_inbox_dropped(inbox_dropped);
  app_message_open(1024, 128);
  app_focus_service_subscribe(focus_handler);

  s_window = window_create();
  window_set_background_color(s_window, GColorWhite);
  window_set_window_handlers(
      s_window, (WindowHandlers){.load = win_load, .unload = win_unload});
  window_stack_push(s_window, true);
  send_ready();
}

static void deinit(void) {
  app_focus_service_unsubscribe();
  window_destroy(s_window);
}

int main(void) {
  init();
  app_event_loop();
  deinit();
}
