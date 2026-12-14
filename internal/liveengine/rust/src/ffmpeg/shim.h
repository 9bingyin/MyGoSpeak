#ifndef LIVEENGINE_FFMPEG_SHIM_H
#define LIVEENGINE_FFMPEG_SHIM_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct LeEncoder LeEncoder;
typedef struct LeDecoder LeDecoder;

typedef struct LePacketOut {
    uint8_t *data;
    size_t size;
    int64_t pts_us;
    int keyframe;
} LePacketOut;

typedef struct LePacketList {
    LePacketOut *items;
    size_t count;
} LePacketList;

typedef struct LeYuvFrameOut {
    int is_nv12; /* 1 = NV12 (y + uv), 0 = I420 (y + u + v) */
    int width;
    int height;
    uint8_t *y;
    size_t y_len;
    int y_stride;
    uint8_t *u;
    size_t u_len;
    int u_stride;
    uint8_t *v;
    size_t v_len;
    int v_stride;
    int matrix;     /* 0 = bt601, 1 = bt709, 2 = bt2020 */
    int full_range; /* 0 = limited, 1 = full */
    int64_t pts_us;
} LeYuvFrameOut;

typedef struct LeYuvList {
    LeYuvFrameOut *items;
    size_t count;
} LeYuvList;

int le_has_encoder(const char *name);
int le_has_decoder(const char *name);
int le_has_hw_type(const char *hw_name);
int le_probe_vaapi_available(void);

LeEncoder *le_encoder_open(
    const char *codec,
    const char *backend,
    int width,
    int height,
    int fps,
    int kbps,
    char *err_buf,
    size_t err_cap
);
void le_encoder_close(LeEncoder *enc);

int le_encoder_encode_bgra(
    LeEncoder *enc,
    int width,
    int height,
    int stride,
    const uint8_t *data,
    int64_t pts_us,
    int force_keyframe,
    LePacketList *out,
    char *err_buf,
    size_t err_cap
);

int le_encoder_encode_i420(
    LeEncoder *enc,
    int width,
    int height,
    const uint8_t *y,
    int y_stride,
    const uint8_t *u,
    int u_stride,
    const uint8_t *v,
    int v_stride,
    int64_t pts_us,
    int force_keyframe,
    LePacketList *out,
    char *err_buf,
    size_t err_cap
);

void le_packet_list_free(LePacketList *list);

LeDecoder *le_decoder_open(
    const char *codec,
    const char *backend,
    char *err_buf,
    size_t err_cap
);
void le_decoder_close(LeDecoder *dec);

int le_decoder_decode(
    LeDecoder *dec,
    const uint8_t *data,
    size_t size,
    int64_t pts_us,
    LeYuvList *out,
    char *err_buf,
    size_t err_cap
);

void le_yuv_list_free(LeYuvList *list);

int le_bgra_to_i420(
    int src_w,
    int src_h,
    int src_stride,
    const uint8_t *src_data,
    int target_height,
    LeYuvFrameOut *out,
    char *err_buf,
    size_t err_cap
);

void le_yuv_frame_free(LeYuvFrameOut *f);

int le_decode_mjpeg_to_bgra(
    const uint8_t *jpeg,
    size_t jpeg_len,
    uint8_t **out_bgra,
    int *out_w,
    int *out_h
);
void *le_yuyv_open(int w, int h, int bt709, int full_range);
int le_yuyv_convert(void *ctx, const uint8_t *src, int stride, int w, int h, uint8_t **out);
void le_yuyv_close(void *ctx);

#ifdef __cplusplus
}
#endif

#endif
