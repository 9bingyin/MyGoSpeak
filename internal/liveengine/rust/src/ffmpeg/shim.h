#ifndef LIVEENGINE_FFMPEG_SHIM_H
#define LIVEENGINE_FFMPEG_SHIM_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct LeEncoder LeEncoder;
typedef struct LeDecoder LeDecoder;
typedef struct LeScaler LeScaler;

typedef struct LePacketMeta {
    size_t offset;
    size_t size;
    int64_t pts_us;
    int keyframe;
} LePacketMeta;

typedef struct LeYuvFrameMeta {
    int has_frame;
    size_t required_bytes;
    int is_nv12; /* 1 = NV12 (y + uv), 0 = I420 (y + u + v) */
    int width;
    int height;
    size_t y_len;
    int y_stride;
    size_t u_len;
    int u_stride;
    size_t v_len;
    int v_stride;
    int matrix;     /* 0 = bt601, 1 = bt709, 2 = bt2020 */
    int full_range; /* 0 = limited, 1 = full */
    int64_t pts_us;
    uint64_t shared_handle;
    uint64_t shared_id;
    uint32_t shared_error;
} LeYuvFrameMeta;

#ifdef LIVEENGINE_OS_WINDOWS
typedef struct LeShare LeShare;
void le_share_close(LeShare *share);
int le_share_nv12(LeShare **cache, void *texture, uintptr_t slice, LeYuvFrameMeta *frame);
#endif

int le_has_encoder(const char *name);
int le_has_decoder(const char *name);
int le_has_hw_decoder(const char *codec, const char *group);
int le_probe_device(const char *group);
int le_probe_encoder(const char *codec, const char *backend);
int le_probe_decoder(const char *codec, const char *backend, const uint8_t *data, size_t size);

LeScaler *le_scaler_open(void);
void le_scaler_close(LeScaler *scaler);

/* Returns: 0 = converted into dst, 1 = dst too small (out->required_bytes set), -1 = error */
int le_scaler_bgra_to_i420_into(
    LeScaler *scaler,
    int src_w,
    int src_h,
    int src_stride,
    const uint8_t *src_data,
    int target_height,
    uint8_t *dst,
    size_t dst_cap,
    LeYuvFrameMeta *out,
    char *err_buf,
    size_t err_cap
);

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

/* Returns: 0 = ok (packets copied into out_buf), 1 = out_buf too small (*required_bytes set, call drain), -1 = error */
int le_encoder_encode_bgra_into(
    LeEncoder *enc,
    int width,
    int height,
    int stride,
    const uint8_t *data,
    int64_t pts_us,
    int force_keyframe,
    uint8_t *out_buf,
    size_t out_cap,
    const LePacketMeta **out_metas,
    size_t *out_count,
    size_t *required_bytes,
    char *err_buf,
    size_t err_cap
);

int le_encoder_encode_yuv_into(
    LeEncoder *enc,
    int width,
    int height,
    const uint8_t *pixels,
    size_t pixels_len,
    int nv12,
    int64_t pts_us,
    int force_keyframe,
    uint8_t *out_buf,
    size_t out_cap,
    const LePacketMeta **out_metas,
    size_t *out_count,
    size_t *required_bytes,
    char *err_buf,
    size_t err_cap
);

#if defined(LIVEENGINE_OS_WINDOWS) || defined(LIVEENGINE_OS_MACOS)
/* Returns: 0 = ok, 1 = out_buf too small, 2 = GPU encoding unsupported (fallback to CPU NV12), -1 = error */
int le_encoder_encode_gpu_into(
    LeEncoder *enc,
    void *device,
    void *texture,
    int width,
    int height,
    int64_t pts_us,
    int force_keyframe,
    uint8_t *out_buf,
    size_t out_cap,
    const LePacketMeta **out_metas,
    size_t *out_count,
    size_t *required_bytes,
    char *err_buf,
    size_t err_cap
);
#endif

int le_encoder_drain_into(
    LeEncoder *enc,
    uint8_t *out_buf,
    size_t out_cap,
    const LePacketMeta **out_metas,
    size_t *out_count,
    size_t *required_bytes,
    char *err_buf,
    size_t err_cap
);

LeDecoder *le_decoder_open(
    const char *codec,
    const char *backend,
    char *err_buf,
    size_t err_cap
);
void le_decoder_close(LeDecoder *dec);
void le_decoder_set_share_texture(LeDecoder *dec, int enabled);

/* Returns: 1 = frame written into dst, 0 = no frame, 2 = dst too small (out->required_bytes set, call drain), -1 = error */
int le_decoder_decode_into(
    LeDecoder *dec,
    const uint8_t *data,
    size_t size,
    int64_t pts_us,
    uint8_t *dst,
    size_t dst_cap,
    LeYuvFrameMeta *out,
    char *err_buf,
    size_t err_cap
);

int le_decoder_drain_into(
    LeDecoder *dec,
    uint8_t *dst,
    size_t dst_cap,
    LeYuvFrameMeta *out,
    char *err_buf,
    size_t err_cap
);

void *le_mjpeg_open(void);
int le_mjpeg_decode(
    void *ctx,
    const uint8_t *jpeg,
    size_t jpeg_len,
    uint8_t **out_bgra,
    int *out_w,
    int *out_h
);
void le_mjpeg_close(void *ctx);

void *le_yuyv_open(int w, int h, int bt709, int full_range);
int le_yuyv_convert(void *ctx, const uint8_t *src, int stride, int w, int h, uint8_t **out);
void le_yuyv_close(void *ctx);

#ifdef __cplusplus
}
#endif

#endif
