#include "shim.h"

#include <limits.h>

#include <libavcodec/avcodec.h>
#include <libavcodec/bsf.h>
#include <libavutil/common.h>
#include <libavutil/error.h>
#include <libavutil/hwcontext.h>
#include <libavutil/imgutils.h>
#include <libavutil/log.h>
#include <libavutil/opt.h>
#include <libavutil/pixdesc.h>
#include <libswscale/swscale.h>

#ifdef LIVEENGINE_OS_WINDOWS
#define COBJMACROS
#include <libavutil/hwcontext_d3d11va.h>
#endif

#ifdef LIVEENGINE_OS_MACOS
#include <VideoToolbox/VideoToolbox.h>
#endif

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static void init_av_log_once(void) {
    static int done = 0;
    if (!done) {
        done = 1;
        av_log_set_level(AV_LOG_ERROR);
    }
}

static void set_err(char *buf, size_t cap, const char *msg) {
    if (buf && cap > 0) {
        snprintf(buf, cap, "%s", msg ? msg : "unknown ffmpeg error");
    }
}

static void set_av_err(char *buf, size_t cap, const char *prefix, int errnum) {
    if (!buf || cap == 0) return;
    char avmsg[128];
    av_strerror(errnum, avmsg, sizeof(avmsg));
    snprintf(buf, cap, "%s: %s (%d)", prefix, avmsg, errnum);
}

static int make_even(int v) {
    if (v <= 2) return 2;
    return (v + 1) & ~1;
}

int le_has_encoder(const char *name) {
    init_av_log_once();
    if (!name || !name[0]) return 0;
    return avcodec_find_encoder_by_name(name) != NULL ? 1 : 0;
}

int le_has_decoder(const char *name) {
    init_av_log_once();
    if (!name || !name[0]) return 0;
    return avcodec_find_decoder_by_name(name) != NULL ? 1 : 0;
}

static enum AVPixelFormat hw_format(const AVCodec *codec, enum AVHWDeviceType type) {
    if (!codec || type == AV_HWDEVICE_TYPE_NONE) return AV_PIX_FMT_NONE;
    for (int i = 0;; i++) {
        const AVCodecHWConfig *cfg = avcodec_get_hw_config(codec, i);
        if (!cfg) return AV_PIX_FMT_NONE;
        if ((cfg->methods & AV_CODEC_HW_CONFIG_METHOD_HW_DEVICE_CTX) && cfg->device_type == type)
            return cfg->pix_fmt;
    }
}

int le_has_hw_decoder(const char *codec, const char *group) {
    return hw_format(avcodec_find_decoder_by_name(codec), av_hwdevice_find_type_by_name(group)) != AV_PIX_FMT_NONE;
}

static int create_device(AVBufferRef **dev, enum AVHWDeviceType type) {
    int ret = av_hwdevice_ctx_create(dev, type, NULL, NULL, 0);
    if (ret < 0 && type == AV_HWDEVICE_TYPE_VAAPI)
        ret = av_hwdevice_ctx_create(dev, type, "/dev/dri/renderD128", NULL, 0);
    return ret;
}

int le_probe_device(const char *group) {
    init_av_log_once();
    enum AVHWDeviceType type = av_hwdevice_find_type_by_name(group);
    if (type == AV_HWDEVICE_TYPE_NONE) return 0;
    AVBufferRef *dev = NULL;
    int ret = create_device(&dev, type);
    av_buffer_unref(&dev);
    return ret >= 0;
}

/* ---------------- Cached BGRA -> I420 Scaler ---------------- */

/* swscale may finish a short row with a full SIMD store. Keep those writes
 * inside an aligned AVFrame, never in the next packed plane or past dst. */
static int scale_i420(struct SwsContext *sws, AVFrame **scratch,
                      const uint8_t *const src[4], const int src_stride[4], int src_h,
                      uint8_t *dst[4], const int stride[4], int w, int h) {
    if (stride[1] % 64 == 0 && w % 2 == 0) {
        return sws_scale(sws, src, src_stride, 0, src_h, dst, stride);
    }
    if (!*scratch) *scratch = av_frame_alloc();
    AVFrame *f = *scratch;
    if (!f) return AVERROR(ENOMEM);
    if (!f->data[0] || f->width != w || f->height != h) {
        av_frame_unref(f);
        f->format = AV_PIX_FMT_YUV420P;
        f->width = w;
        f->height = h;
        int ret = av_frame_get_buffer(f, 64);
        if (ret < 0) return ret;
    }
    int rows = sws_scale(sws, src, src_stride, 0, src_h, f->data, f->linesize);
    if (rows == h) {
        const uint8_t *planes[4] = { f->data[0], f->data[1], f->data[2], NULL };
        av_image_copy(dst, stride, planes, f->linesize, AV_PIX_FMT_YUV420P, w, h);
    }
    return rows;
}

struct LeScaler {
    struct SwsContext *sws;
    AVFrame *scratch;
    int src_w;
    int src_h;
    int dst_w;
    int dst_h;
};

LeScaler *le_scaler_open(void) {
    init_av_log_once();
    return (LeScaler *)calloc(1, sizeof(LeScaler));
}

void le_scaler_close(LeScaler *scaler) {
    if (!scaler) return;
    if (scaler->sws) sws_freeContext(scaler->sws);
    av_frame_free(&scaler->scratch);
    free(scaler);
}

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
) {
    memset(out, 0, sizeof(*out));
    if (!scaler || !src_data || src_w <= 0 || src_h <= 0 || src_stride < 0 || src_w > src_stride / 4) {
        set_err(err_buf, err_cap, "invalid BGRA input");
        return -1;
    }
    /* HEVC and other 4:2:0 encoders need even dimensions in this pipeline.
     * At native resolution, pad an odd window on the right/bottom instead of
     * stretching the whole desktop by one pixel and blurring text. */
    int downscale = target_height > 0 && src_h > target_height;
    int dst_h = make_even(downscale ? target_height : src_h);
    int dst_w = make_even(downscale ? (int)((int64_t)src_w * target_height / src_h) : src_w);
    int w = downscale ? dst_w : src_w;
    int h = downscale ? dst_h : src_h;
    int cw = dst_w / 2, ch = dst_h / 2;

    size_t y_len = (size_t)dst_w * (size_t)dst_h;
    size_t u_len = (size_t)cw * (size_t)ch;
    size_t v_len = u_len;
    size_t total = y_len + u_len + v_len;

    out->is_nv12 = 0;
    out->width = dst_w;
    out->height = dst_h;
    out->y_stride = dst_w;
    out->u_stride = cw;
    out->v_stride = cw;
    out->y_len = y_len;
    out->u_len = u_len;
    out->v_len = v_len;
    out->matrix = 1; /* bt709 */
    out->full_range = 0;

    if (!dst || dst_cap < total) {
        out->has_frame = 0;
        out->required_bytes = total;
        return 1;
    }

    if (!scaler->sws || scaler->src_w != src_w || scaler->src_h != src_h ||
        scaler->dst_w != w || scaler->dst_h != h) {
        if (scaler->sws) {
            sws_freeContext(scaler->sws);
            scaler->sws = NULL;
        }
        /* Blend from Catmull-Rom (B=0, C=0.5) at mild downscale to sharper
         * bicubic (B=-1, C=0.5) at 2:1+ so thin strokes stay separated
         * without heavy ringing or bitrate spikes during scrolling. */
        const double detail = av_clipd(1.5 * src_h / h - 2.0, 0.0, 1.0);
        const double cubic[] = {-detail, 0.5};
        scaler->sws = sws_getContext(
            src_w, src_h, AV_PIX_FMT_BGRA,
            w, h, AV_PIX_FMT_YUV420P,
            downscale ? (SWS_BICUBIC | SWS_FULL_CHR_H_INP | SWS_ACCURATE_RND) : SWS_BILINEAR,
            NULL, NULL, downscale ? cubic : NULL
        );
        if (!scaler->sws) {
            set_err(err_buf, err_cap, "sws_getContext failed");
            return -1;
        }
        const int *coeff = sws_getCoefficients(SWS_CS_ITU709);
        sws_setColorspaceDetails(scaler->sws, coeff, 1, coeff, 0, 0, 1 << 16, 1 << 16);
        scaler->src_w = src_w;
        scaler->src_h = src_h;
        scaler->dst_w = w;
        scaler->dst_h = h;
    }

    const uint8_t *src_slices[4] = { src_data, NULL, NULL, NULL };
    int src_strides[4] = { src_stride, 0, 0, 0 };
    uint8_t *dst_planes[4] = { dst, dst + y_len, dst + y_len + u_len, NULL };
    int dst_strides[4] = { dst_w, cw, cw, 0 };
    int rows = scale_i420(scaler->sws, &scaler->scratch, src_slices, src_strides, src_h,
                          dst_planes, dst_strides, w, h);
    if (rows != h) {
        set_err(err_buf, err_cap, "BGRA to I420 conversion failed");
        return -1;
    }
    /* swscale already rounds chroma plane sizes up. Only luma needs padding. */
    if (w < dst_w) {
        for (int y = 0; y < h; y++) {
            uint8_t *row = dst + (size_t)y * dst_w;
            row[w] = row[w - 1];
        }
    }
    if (h < dst_h) {
        memcpy(dst + (size_t)h * dst_w, dst + (size_t)(h - 1) * dst_w, dst_w);
    }
    out->has_frame = 1;
    out->required_bytes = 0;
    return 0;
}

/* ---------------- Encoder ---------------- */

enum EncoderMode { CPU_INPUT, MF_HARDWARE, GPU_INPUT };

struct LeEncoder {
    char codec[16];
    char backend[64];
    AVBSFContext *filter;
    int out_w;
    int out_h;
    int fps;
    int kbps;
    int use_vaapi;
    int gpu_input;
    int compat;
    void *d3d11_dev;
    enum AVPixelFormat sw_fmt;

    AVCodecContext *ctx;
    AVBufferRef *hw_device_ctx;
    AVFrame *sw_frame;
    AVFrame *hw_frame;
    AVPacket *pkt;
    struct SwsContext *sws;
    int sws_src_w;
    int sws_src_h;
    int sws_src_fmt;
    int64_t frame_index;

    /* Reusable packet metadata and overflow staging buffer (avoids per-packet malloc). */
    LePacketMeta *metas;
    size_t metas_cap;
    size_t metas_count;
    uint8_t *pending_data;
    size_t pending_len;
    size_t pending_cap;
};

static int init_packet_filter(LeEncoder *enc) {
    AVCodecContext *ctx = enc->ctx;
    if (!ctx->extradata_size || ctx->codec_id == AV_CODEC_ID_AV1) return 0;
    const char *name = "dump_extra";
    if (ctx->extradata[0] == 1) {
        name = ctx->codec_id == AV_CODEC_ID_H264 ? "h264_mp4toannexb" : "hevc_mp4toannexb";
    }
    const AVBitStreamFilter *filter = av_bsf_get_by_name(name);
    if (!filter) return AVERROR_BSF_NOT_FOUND;
    int ret = av_bsf_alloc(filter, &enc->filter);
    if (ret < 0) return ret;
    enc->filter->time_base_in = ctx->time_base;
    ret = avcodec_parameters_from_context(enc->filter->par_in, ctx);
    return ret < 0 ? ret : av_bsf_init(enc->filter);
}

static int encoder_discard_packets(LeEncoder *enc) {
    int ret;
    do {
        ret = avcodec_receive_packet(enc->ctx, enc->pkt);
    } while (ret == 0);
    return ret;
}

static void encoder_destroy_ctx(LeEncoder *enc) {
    // SVT-AV1 requires EOS after the first frame, even when discarding output on resize or close.
    if (enc->ctx && enc->pkt && enc->ctx->frame_num > 0 && !strcmp(enc->backend, "libsvtav1")) {
        int ret = avcodec_send_frame(enc->ctx, NULL);
        if (ret == AVERROR(EAGAIN)) {
            ret = encoder_discard_packets(enc);
            if (ret == AVERROR(EAGAIN)) ret = avcodec_send_frame(enc->ctx, NULL);
        }
        if (ret == 0) ret = encoder_discard_packets(enc);
        if (ret != AVERROR_EOF) av_log(enc->ctx, AV_LOG_ERROR, "SVT-AV1 flush: %s\n", av_err2str(ret));
    }
    if (enc->sws) {
        sws_freeContext(enc->sws);
        enc->sws = NULL;
    }
    if (enc->sw_frame) av_frame_free(&enc->sw_frame);
    if (enc->hw_frame) av_frame_free(&enc->hw_frame);
    if (enc->pkt) av_packet_free(&enc->pkt);
    if (enc->ctx) avcodec_free_context(&enc->ctx);
    if (enc->hw_device_ctx) av_buffer_unref(&enc->hw_device_ctx);
    av_bsf_free(&enc->filter);
    enc->use_vaapi = 0;
    enc->gpu_input = 0;
    enc->d3d11_dev = NULL;
    enc->sws_src_w = 0;
    enc->sws_src_h = 0;
    enc->sws_src_fmt = AV_PIX_FMT_NONE;
    enc->metas_count = 0;
    enc->pending_len = 0;
}

static int encoder_try_init_ctx(LeEncoder *enc, int w, int h, enum EncoderMode mode, void *d3d11_dev, char *err_buf, size_t err_cap) {
    /* Reuse a supported preset on resize, not across devices or input paths.
     * A failed D3D11 open can mean the capture adapter is the wrong GPU. */
    if (!enc->ctx || enc->d3d11_dev != d3d11_dev) enc->compat = 0;
    encoder_destroy_ctx(enc);

    w = make_even(w);
    h = make_even(h);
    enc->out_w = w;
    enc->out_h = h;

    const AVCodec *codec = avcodec_find_encoder_by_name(enc->backend);
    if (!codec) {
        set_err(err_buf, err_cap, "encoder backend not found");
        return -1;
    }

    enc->ctx = avcodec_alloc_context3(codec);
    if (!enc->ctx) {
        set_err(err_buf, err_cap, "failed to allocate AVCodecContext");
        return -1;
    }

    enc->frame_index = 0;
    enc->ctx->width = w;
    enc->ctx->height = h;
    enc->ctx->time_base = (AVRational){1, 1000000};
    enc->ctx->framerate = (AVRational){enc->fps > 0 ? enc->fps : 30, 1};
    enc->ctx->bit_rate = (int64_t)enc->kbps * 1000;
    enc->ctx->rc_max_rate = (int64_t)enc->kbps * 1250;
    enc->ctx->rc_buffer_size = (int64_t)enc->kbps * 1500;
    /* Keep a bounded recovery interval even when a viewer's PLI is lost. */
    enc->ctx->gop_size = enc->ctx->framerate.num * 6;
    enc->ctx->max_b_frames = 0;
    enc->ctx->flags |= AV_CODEC_FLAG_LOW_DELAY;
    enc->ctx->color_primaries = AVCOL_PRI_BT709;
    enc->ctx->color_trc = AVCOL_TRC_BT709;
    enc->ctx->colorspace = AVCOL_SPC_BT709;
    enc->ctx->color_range = AVCOL_RANGE_MPEG;

    enc->use_vaapi = strstr(enc->backend, "_vaapi") != NULL;
    enc->sw_fmt = AV_PIX_FMT_YUV420P;

#ifdef LIVEENGINE_OS_WINDOWS
    if (d3d11_dev && (strstr(enc->backend, "_nvenc") || strstr(enc->backend, "_amf"))) {
        enc->gpu_input = 1;
        enc->d3d11_dev = d3d11_dev;
        enc->sw_fmt = AV_PIX_FMT_NV12;
        enc->ctx->pix_fmt = AV_PIX_FMT_D3D11;

        AVBufferRef *dev_ref = av_hwdevice_ctx_alloc(AV_HWDEVICE_TYPE_D3D11VA);
        if (!dev_ref) {
            set_err(err_buf, err_cap, "failed to alloc d3d11va hwdevice ctx");
            encoder_destroy_ctx(enc);
            return -1;
        }
        AVHWDeviceContext *hwdev = (AVHWDeviceContext *)dev_ref->data;
        AVD3D11VADeviceContext *d3d_hwctx = (AVD3D11VADeviceContext *)hwdev->hwctx;
        ID3D11Device *dev = (ID3D11Device *)d3d11_dev;
        ID3D11Device_AddRef(dev);
        d3d_hwctx->device = dev;
        int ret = av_hwdevice_ctx_init(dev_ref);
        if (ret < 0) {
            av_buffer_unref(&dev_ref);
            set_av_err(err_buf, err_cap, "d3d11va hwdevice init failed", ret);
            encoder_destroy_ctx(enc);
            return -1;
        }
        enc->hw_device_ctx = dev_ref;

        AVBufferRef *hw_frames_ref = av_hwframe_ctx_alloc(enc->hw_device_ctx);
        if (!hw_frames_ref) {
            set_err(err_buf, err_cap, "failed to alloc d3d11va hwframe ctx");
            encoder_destroy_ctx(enc);
            return -1;
        }
        AVHWFramesContext *frames_ctx = (AVHWFramesContext *)hw_frames_ref->data;
        frames_ctx->format = AV_PIX_FMT_D3D11;
        frames_ctx->sw_format = AV_PIX_FMT_NV12;
        frames_ctx->width = w;
        frames_ctx->height = h;
        frames_ctx->initial_pool_size = 0;
        AVD3D11VAFramesContext *d3d_frames = (AVD3D11VAFramesContext *)frames_ctx->hwctx;
        d3d_frames->BindFlags = D3D11_BIND_SHADER_RESOURCE | D3D11_BIND_RENDER_TARGET;
        ret = av_hwframe_ctx_init(hw_frames_ref);
        if (ret < 0) {
            av_buffer_unref(&hw_frames_ref);
            set_av_err(err_buf, err_cap, "d3d11va hwframe init failed", ret);
            encoder_destroy_ctx(enc);
            return -1;
        }
        enc->ctx->hw_frames_ctx = hw_frames_ref;
    } else
#elif defined(LIVEENGINE_OS_MACOS)
    if (mode == GPU_INPUT) {
        enc->gpu_input = 1;
        enc->ctx->pix_fmt = AV_PIX_FMT_VIDEOTOOLBOX;
        enc->ctx->sw_pix_fmt = AV_PIX_FMT_NV12;
    } else
#else
    (void)d3d11_dev;
#endif
    if (enc->use_vaapi) {
        enc->sw_fmt = AV_PIX_FMT_NV12;
        enc->ctx->pix_fmt = AV_PIX_FMT_VAAPI;
        int ret = create_device(&enc->hw_device_ctx, AV_HWDEVICE_TYPE_VAAPI);
        if (ret < 0) {
            set_av_err(err_buf, err_cap, "vaapi hwdevice init failed", ret);
            encoder_destroy_ctx(enc);
            return -1;
        }
        AVBufferRef *hw_frames_ref = av_hwframe_ctx_alloc(enc->hw_device_ctx);
        if (!hw_frames_ref) {
            set_err(err_buf, err_cap, "failed to alloc vaapi hwframe ctx");
            encoder_destroy_ctx(enc);
            return -1;
        }
        AVHWFramesContext *frames_ctx = (AVHWFramesContext *)hw_frames_ref->data;
        frames_ctx->format = AV_PIX_FMT_VAAPI;
        frames_ctx->sw_format = AV_PIX_FMT_NV12;
        frames_ctx->width = w;
        frames_ctx->height = h;
        frames_ctx->initial_pool_size = 8;
        ret = av_hwframe_ctx_init(hw_frames_ref);
        if (ret < 0) {
            av_buffer_unref(&hw_frames_ref);
            set_av_err(err_buf, err_cap, "vaapi hwframe init failed", ret);
            encoder_destroy_ctx(enc);
            return -1;
        }
        enc->ctx->hw_frames_ctx = hw_frames_ref;
    } else if (strstr(enc->backend, "_nvenc") || strstr(enc->backend, "_amf") ||
               strstr(enc->backend, "_mf") || strstr(enc->backend, "_qsv") ||
               strstr(enc->backend, "_videotoolbox")) {
        enc->sw_fmt = AV_PIX_FMT_NV12;
        enc->ctx->pix_fmt = AV_PIX_FMT_NV12;
    } else {
        enc->sw_fmt = AV_PIX_FMT_YUV420P;
        enc->ctx->pix_fmt = AV_PIX_FMT_YUV420P;
    }

    if (strstr(enc->backend, "_nvenc")) {
        const char *preset = (!enc->compat && enc->fps <= 30) ? "p5" : "p4";
        const char *multipass = enc->compat ? "qres" : "fullres";
        av_opt_set(enc->ctx->priv_data, "preset", preset, 0);
        av_opt_set(enc->ctx->priv_data, "tune", "ll", 0);
        av_opt_set(enc->ctx->priv_data, "multipass", multipass, 0);
        av_opt_set(enc->ctx->priv_data, "zerolatency", "1", 0);
        av_opt_set_int(enc->ctx->priv_data, "delay", 0, 0);
        av_opt_set(enc->ctx->priv_data, "rc", "vbr", 0);
        av_opt_set_int(enc->ctx->priv_data, "spatial-aq", 1, 0);
        av_opt_set_int(enc->ctx->priv_data, "aq-strength", 8, 0);
        av_opt_set_int(enc->ctx->priv_data, "forced-idr", 1, 0);
        if (!enc->compat && strcmp(enc->codec, "AV1") != 0) {
            av_opt_set_int(enc->ctx->priv_data, "weighted_pred", 1, 0);
        }
        if (strcmp(enc->codec, "H264") == 0) {
            av_opt_set(enc->ctx->priv_data, "profile", "high", 0);
        }
    } else if (strstr(enc->backend, "_amf")) {
        if (enc->compat || av_opt_set(enc->ctx->priv_data, "usage", "lowlatency_high_quality", 0) < 0) {
            enc->compat = 1;
            av_opt_set(enc->ctx->priv_data, "usage", "lowlatency", 0);
        }
        av_opt_set(enc->ctx->priv_data, "quality", enc->compat ? "balanced" : "quality", 0);
        av_opt_set(enc->ctx->priv_data, "rc", "vbr_latency", 0);
        /* AMF has its own B-frame pattern and preanalysis queue. */
        av_opt_set_int(enc->ctx->priv_data, "preanalysis", 0, 0);
        av_opt_set_int(enc->ctx->priv_data, "pa_lookahead_buffer_depth", 0, 0);
        if (strcmp(enc->codec, "H265") != 0) {
            av_opt_set_int(enc->ctx->priv_data, "bf", 0, 0);
            av_opt_set_int(enc->ctx->priv_data, "pa_adaptive_mini_gop", 0, 0);
        }
        av_opt_set_int(enc->ctx->priv_data, "async_depth", enc->compat ? 2 : 1, 0);
        av_opt_set_int(enc->ctx->priv_data, "filler_data", 0, 0);
        if (!enc->compat) {
            av_opt_set_int(enc->ctx->priv_data, "high_motion_quality_boost_enable", 1, 0);
        }
        av_opt_set_int(enc->ctx->priv_data, strcmp(enc->codec, "AV1") == 0 ? "aq_mode" : "vbaq", 1, 0);
        int ret = av_opt_set_int(enc->ctx->priv_data, "forced_idr", 1, 0);
        if (ret < 0) {
            set_av_err(err_buf, err_cap, "AMF forced_idr", ret);
            encoder_destroy_ctx(enc);
            return -1;
        }
        if (strcmp(enc->codec, "H264") == 0) {
            av_opt_set(enc->ctx->priv_data, "profile", "high", 0);
        } else {
            const char *mode = strcmp(enc->codec, "AV1") == 0 ? "frame" : "idr";
            av_opt_set(enc->ctx->priv_data, "header_insertion_mode", mode, 0);
        }
    } else if (strstr(enc->backend, "_mf")) {
        if (av_opt_set_int(enc->ctx->priv_data, "hw_encoding", mode == MF_HARDWARE, 0) < 0 && mode == MF_HARDWARE) {
            encoder_destroy_ctx(enc);
            return -1;
        }
        av_opt_set(enc->ctx->priv_data, "rate_control", "cbr", 0);
        av_opt_set(enc->ctx->priv_data, "scenario", "live_streaming", 0);
    } else if (strstr(enc->backend, "_qsv")) {
        av_opt_set(enc->ctx->priv_data, "preset", "medium", 0);
        av_opt_set_int(enc->ctx->priv_data, "async_depth", 1, 0);
    } else if (strstr(enc->backend, "_videotoolbox")) {
        av_opt_set_int(enc->ctx->priv_data, "realtime", 1, 0);
    } else if (strstr(enc->backend, "_vaapi")) {
        av_opt_set(enc->ctx->priv_data, "rc_mode", "CBR", 0);
        av_opt_set_int(enc->ctx->priv_data, "async_depth", 1, 0);
    } else if (!strcmp(enc->backend, "libx264") || !strcmp(enc->backend, "libx265")) {
        int x264 = !strcmp(enc->backend, "libx264");
        av_opt_set(enc->ctx->priv_data, "preset", x264 ? "veryfast" : "ultrafast", 0);
        av_opt_set(enc->ctx->priv_data, "tune", "zerolatency", 0);
        av_opt_set_int(enc->ctx->priv_data, "forced-idr", 1, 0);
        const char *params = x264 ? "x264-params" : "x265-params";
        av_opt_set(enc->ctx->priv_data, params, x264 ? "repeat-headers=1:aq-mode=2" : "repeat-headers=1", 0);
    } else if (!strcmp(enc->backend, "libsvtav1")) {
        enc->ctx->rc_max_rate = enc->ctx->bit_rate;
        av_opt_set_int(enc->ctx->priv_data, "preset", 9, 0);
        av_opt_set(enc->ctx->priv_data, "svtav1-params", "lookahead=0:pred-struct=1:rc=2", 0);
    } else if (strcmp(enc->backend, "libaom-av1") == 0) {
        av_opt_set(enc->ctx->priv_data, "usage", "realtime", 0);
        av_opt_set_int(enc->ctx->priv_data, "cpu-used", 8, 0);
        av_opt_set_int(enc->ctx->priv_data, "lag-in-frames", 0, 0);
    }

    int ret = avcodec_open2(enc->ctx, codec, NULL);
    if (ret < 0) {
        if (!enc->compat && ret != AVERROR(ENOMEM) &&
            (strstr(enc->backend, "_nvenc") || strstr(enc->backend, "_amf"))) {
            enc->compat = 1;
            return encoder_try_init_ctx(enc, w, h, mode, d3d11_dev, err_buf, err_cap);
        }
        set_av_err(err_buf, err_cap, "avcodec_open2 encoder failed", ret);
        encoder_destroy_ctx(enc);
        return -1;
    }

    enc->pkt = av_packet_alloc();
    if (!enc->pkt) {
        set_err(err_buf, err_cap, "failed to allocate packet");
        encoder_destroy_ctx(enc);
        return -1;
    }
    if (!enc->gpu_input) {
        enc->sw_frame = av_frame_alloc();
        if (!enc->sw_frame) {
            set_err(err_buf, err_cap, "failed to allocate sw_frame");
            encoder_destroy_ctx(enc);
            return -1;
        }
        enc->sw_frame->format = enc->sw_fmt;
        enc->sw_frame->width = w;
        enc->sw_frame->height = h;
        enc->sw_frame->color_primaries = AVCOL_PRI_BT709;
        enc->sw_frame->color_trc = AVCOL_TRC_BT709;
        enc->sw_frame->colorspace = AVCOL_SPC_BT709;
        enc->sw_frame->color_range = AVCOL_RANGE_MPEG;
        ret = av_frame_get_buffer(enc->sw_frame, 32);
        if (ret < 0) {
            set_av_err(err_buf, err_cap, "av_frame_get_buffer failed", ret);
            encoder_destroy_ctx(enc);
            return -1;
        }
    }

    if (enc->use_vaapi || enc->gpu_input) {
        enc->hw_frame = av_frame_alloc();
        if (!enc->hw_frame) {
            set_err(err_buf, err_cap, "failed to allocate hw_frame");
            encoder_destroy_ctx(enc);
            return -1;
        }
    }

    ret = init_packet_filter(enc);
    if (ret < 0) {
        set_av_err(err_buf, err_cap, "encoder bitstream filter", ret);
        encoder_destroy_ctx(enc);
        return -1;
    }
    return 0;
}

static int encoder_init_ctx(LeEncoder *enc, int w, int h, char *err_buf, size_t err_cap) {
    if (strstr(enc->backend, "_mf") && encoder_try_init_ctx(enc, w, h, MF_HARDWARE, NULL, err_buf, err_cap) == 0) {
        return 0;
    }
    return encoder_try_init_ctx(enc, w, h, CPU_INPUT, NULL, err_buf, err_cap);
}

LeEncoder *le_encoder_open(
    const char *codec,
    const char *backend,
    int width,
    int height,
    int fps,
    int kbps,
    char *err_buf,
    size_t err_cap
) {
    init_av_log_once();
    LeEncoder *enc = (LeEncoder *)calloc(1, sizeof(LeEncoder));
    if (!enc) {
        set_err(err_buf, err_cap, "out of memory");
        return NULL;
    }
    snprintf(enc->codec, sizeof(enc->codec), "%s", codec ? codec : "H264");
    snprintf(enc->backend, sizeof(enc->backend), "%s", backend ? backend : "");
    enc->fps = fps > 0 ? fps : 30;
    enc->kbps = kbps > 0 ? kbps : 6000;
    enc->sws_src_fmt = AV_PIX_FMT_NONE;

    if (width > 0 && height > 0) {
        if (encoder_init_ctx(enc, width, height, err_buf, err_cap) < 0) {
            free(enc);
            return NULL;
        }
    }
    return enc;
}

void le_encoder_close(LeEncoder *enc) {
    if (!enc) return;
    encoder_destroy_ctx(enc);
    free(enc->metas);
    free(enc->pending_data);
    free(enc);
}

static int ensure_encoder_size(LeEncoder *enc, int src_w, int src_h, char *err_buf, size_t err_cap) {
    int dst_w = make_even(src_w);
    int dst_h = make_even(src_h);
    if (!enc->ctx || enc->gpu_input || enc->out_w != dst_w || enc->out_h != dst_h) {
        return encoder_init_ctx(enc, dst_w, dst_h, err_buf, err_cap);
    }
    return 0;
}

static int ensure_sws(LeEncoder *enc, int src_w, int src_h, enum AVPixelFormat src_fmt) {
    if (enc->sws && enc->sws_src_w == src_w && enc->sws_src_h == src_h && enc->sws_src_fmt == (int)src_fmt) {
        return 0;
    }
    if (enc->sws) sws_freeContext(enc->sws);
    enc->sws = sws_getContext(
        src_w, src_h, src_fmt,
        enc->out_w, enc->out_h, enc->sw_fmt,
        SWS_BILINEAR, NULL, NULL, NULL
    );
    if (!enc->sws) return -1;
    const int *src_coeff = sws_getCoefficients(SWS_CS_ITU709);
    const int *dst_coeff = sws_getCoefficients(SWS_CS_ITU709);
    int src_range = (src_fmt == AV_PIX_FMT_BGRA) ? 1 : 0;
    sws_setColorspaceDetails(enc->sws, src_coeff, src_range, dst_coeff, 0, 0, 1 << 16, 1 << 16);
    enc->sws_src_w = src_w;
    enc->sws_src_h = src_h;
    enc->sws_src_fmt = (int)src_fmt;
    return 0;
}

static int encoder_append_pending(LeEncoder *enc, const uint8_t *data, size_t len) {
    size_t need = enc->pending_len + len;
    if (need > enc->pending_cap) {
        size_t next_cap = enc->pending_cap ? enc->pending_cap * 2 : 256 * 1024;
        while (next_cap < need) next_cap *= 2;
        uint8_t *next = (uint8_t *)realloc(enc->pending_data, next_cap);
        if (!next) return -1;
        enc->pending_data = next;
        enc->pending_cap = next_cap;
    }
    if (len > 0) {
        memcpy(enc->pending_data + enc->pending_len, data, len);
        enc->pending_len += len;
    }
    return 0;
}

static int encoder_receive_packet(LeEncoder *enc, char *err_buf, size_t err_cap) {
    int ret = avcodec_receive_packet(enc->ctx, enc->pkt);
    if (ret == AVERROR(EAGAIN) || ret == AVERROR_EOF) return 0;
    if (ret < 0) {
        set_av_err(err_buf, err_cap, "avcodec_receive_packet failed", ret);
        return -1;
    }
    if (enc->filter) {
        ret = av_bsf_send_packet(enc->filter, enc->pkt);
        if (ret >= 0) ret = av_bsf_receive_packet(enc->filter, enc->pkt);
        if (ret < 0) {
            set_av_err(err_buf, err_cap, "filter encoded packet", ret);
            return -1;
        }
    }
    return 1;
}

static int encoder_drain(
    LeEncoder *enc,
    int64_t pts_us,
    int force_keyframe,
    uint8_t *out_buf,
    size_t out_cap,
    const LePacketMeta **out_metas,
    size_t *out_count,
    size_t *required_bytes,
    char *err_buf,
    size_t err_cap
) {
    *out_metas = NULL;
    *out_count = 0;
    *required_bytes = 0;
    enc->metas_count = 0;
    enc->pending_len = 0;

    AVFrame *send_frame = enc->sw_frame;
    if (enc->gpu_input) {
        send_frame = enc->hw_frame;
    } else if (enc->use_vaapi) {
        av_frame_unref(enc->hw_frame);
        int ret = av_hwframe_get_buffer(enc->ctx->hw_frames_ctx, enc->hw_frame, 0);
        if (ret < 0) {
            set_av_err(err_buf, err_cap, "vaapi hwframe alloc failed", ret);
            return -1;
        }
        ret = av_hwframe_transfer_data(enc->hw_frame, enc->sw_frame, 0);
        if (ret < 0) {
            set_av_err(err_buf, err_cap, "vaapi hwframe upload failed", ret);
            return -1;
        }
        send_frame = enc->hw_frame;
    }

    send_frame->pts = pts_us;
    if (force_keyframe || enc->frame_index == 0) {
        send_frame->pict_type = AV_PICTURE_TYPE_I;
        send_frame->flags |= AV_FRAME_FLAG_KEY;
    } else {
        send_frame->pict_type = AV_PICTURE_TYPE_NONE;
        send_frame->flags &= ~AV_FRAME_FLAG_KEY;
    }
    enc->frame_index++;

    int ret = avcodec_send_frame(enc->ctx, send_frame);
    if (ret < 0) {
        set_av_err(err_buf, err_cap, "avcodec_send_frame failed", ret);
        return -1;
    }

    size_t written = 0;
    int overflow = 0;
    while (1) {
        ret = encoder_receive_packet(enc, err_buf, err_cap);
        if (ret == 0) break;
        if (ret < 0) {
            enc->metas_count = 0;
            enc->pending_len = 0;
            return -1;
        }
        if (enc->metas_count == enc->metas_cap) {
            size_t next_cap = enc->metas_cap ? enc->metas_cap * 2 : 8;
            LePacketMeta *next = (LePacketMeta *)realloc(enc->metas, next_cap * sizeof(LePacketMeta));
            if (!next) {
                enc->metas_count = 0;
                enc->pending_len = 0;
                set_err(err_buf, err_cap, "out of memory");
                return -1;
            }
            enc->metas = next;
            enc->metas_cap = next_cap;
        }

        size_t total = (size_t)enc->pkt->size;
        size_t offset = overflow ? enc->pending_len : written;
        if (!overflow && out_buf && total <= out_cap - written) {
            if (total > 0) {
                memcpy(out_buf + written, enc->pkt->data, total);
            }
            written += total;
        } else {
            if (!overflow) {
                overflow = 1;
                if (written > 0 && encoder_append_pending(enc, out_buf, written) < 0) {
                    enc->metas_count = 0;
                    enc->pending_len = 0;
                    set_err(err_buf, err_cap, "out of memory");
                    return -1;
                }
                offset = enc->pending_len;
            }
            if (encoder_append_pending(enc, enc->pkt->data, total) < 0) {
                enc->metas_count = 0;
                enc->pending_len = 0;
                set_err(err_buf, err_cap, "out of memory");
                return -1;
            }
        }

        LePacketMeta *item = &enc->metas[enc->metas_count++];
        item->offset = offset;
        item->size = total;
        item->pts_us = enc->pkt->pts != AV_NOPTS_VALUE ? enc->pkt->pts : pts_us;
        item->keyframe = (enc->pkt->flags & AV_PKT_FLAG_KEY) != 0;
    }

    if (overflow) {
        *required_bytes = enc->pending_len;
        return 1;
    }
    *out_metas = enc->metas;
    *out_count = enc->metas_count;
    return 0;
}

int le_probe_encoder(const char *codec, const char *backend) {
    LeEncoder *enc = le_encoder_open(codec, backend, 0, 0, 30, 1000, NULL, 0);
    if (!enc) return 0;
    int ok = 0;
    // Some AMF drivers reject 256x144 for HEVC and AV1 but encode 720p.
    const int amf = strstr(enc->backend, "_amf") != NULL;
    // Do not retry with the software MFT on a hardware probe.
    if (encoder_try_init_ctx(enc, amf ? 1280 : 256, amf ? 720 : 144, MF_HARDWARE, NULL, NULL, 0) < 0) goto done;
    AVFrame *frame = enc->sw_frame;
    ptrdiff_t strides[4] = { frame->linesize[0], frame->linesize[1], frame->linesize[2], 0 };
    if (av_image_fill_black(frame->data, strides, enc->sw_fmt, AVCOL_RANGE_MPEG, frame->width, frame->height) < 0) goto done;

    const LePacketMeta *metas;
    size_t count, bytes;
    if (encoder_drain(enc, 0, 1, NULL, 0, &metas, &count, &bytes, NULL, 0) < 0) goto done;
    ok = bytes > 0;
    if (!ok && avcodec_send_frame(enc->ctx, NULL) == 0)
        ok = encoder_receive_packet(enc, NULL, 0) > 0 && enc->pkt->size > 0;
done:
    le_encoder_close(enc);
    return ok;
}

int le_encoder_drain_into(
    LeEncoder *enc,
    uint8_t *out_buf,
    size_t out_cap,
    const LePacketMeta **out_metas,
    size_t *out_count,
    size_t *required_bytes,
    char *err_buf,
    size_t err_cap
) {
    *out_metas = NULL;
    *out_count = 0;
    *required_bytes = 0;
    if (!enc) {
        set_err(err_buf, err_cap, "encoder closed");
        return -1;
    }
    if (enc->pending_len == 0) {
        return 0;
    }
    if (!out_buf || out_cap < enc->pending_len) {
        *required_bytes = enc->pending_len;
        return 1;
    }
    memcpy(out_buf, enc->pending_data, enc->pending_len);
    *out_metas = enc->metas;
    *out_count = enc->metas_count;
    enc->pending_len = 0;
    return 0;
}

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
) {
    if (!enc || !data || width <= 0 || height <= 0 || stride < 0 || width > stride / 4) {
        set_err(err_buf, err_cap, "invalid BGRA frame");
        return -1;
    }
    if (ensure_encoder_size(enc, width, height, err_buf, err_cap) < 0) return -1;
    if (ensure_sws(enc, width, height, AV_PIX_FMT_BGRA) < 0) {
        set_err(err_buf, err_cap, "sws_getContext failed");
        return -1;
    }
    if (av_frame_make_writable(enc->sw_frame) < 0) {
        set_err(err_buf, err_cap, "av_frame_make_writable failed");
        return -1;
    }
    const uint8_t *src_slices[4] = { data, NULL, NULL, NULL };
    int src_strides[4] = { stride, 0, 0, 0 };
    if (sws_scale(enc->sws, src_slices, src_strides, 0, height, enc->sw_frame->data, enc->sw_frame->linesize) != enc->out_h) {
        set_err(err_buf, err_cap, "BGRA conversion failed");
        return -1;
    }
    return encoder_drain(enc, pts_us, force_keyframe, out_buf, out_cap, out_metas, out_count, required_bytes, err_buf, err_cap);
}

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
) {
    size_t area = (size_t)width * height;
    if (!enc || !pixels || width < 2 || height < 2 || width > 16384 || height > 16384 ||
        (width & 1) || (height & 1) || pixels_len < area + area / 2) {
        set_err(err_buf, err_cap, nv12 ? "invalid NV12 frame" : "invalid I420 frame");
        return -1;
    }
    if (ensure_encoder_size(enc, width, height, err_buf, err_cap) < 0) return -1;
    if (av_frame_make_writable(enc->sw_frame) < 0) {
        set_err(err_buf, err_cap, "av_frame_make_writable failed");
        return -1;
    }
    enum AVPixelFormat fmt = nv12 ? AV_PIX_FMT_NV12 : AV_PIX_FMT_YUV420P;
    const uint8_t *chroma = pixels + area;
    const uint8_t *src_slices[4] = { pixels, chroma, nv12 ? NULL : chroma + area / 4, NULL };
    int src_strides[4] = { width, nv12 ? width : width / 2, nv12 ? 0 : width / 2, 0 };
    if (enc->sw_fmt == fmt && width == enc->out_w && height == enc->out_h) {
        av_image_copy(enc->sw_frame->data, enc->sw_frame->linesize, src_slices, src_strides, fmt, width, height);
    } else if (ensure_sws(enc, width, height, fmt) < 0 ||
               sws_scale(enc->sws, src_slices, src_strides, 0, height, enc->sw_frame->data, enc->sw_frame->linesize) != enc->out_h) {
        set_err(err_buf, err_cap, nv12 ? "NV12 conversion failed" : "I420 conversion failed");
        return -1;
    }
    return encoder_drain(enc, pts_us, force_keyframe, out_buf, out_cap, out_metas, out_count, required_bytes, err_buf, err_cap);
}

#ifdef LIVEENGINE_OS_MACOS
static void release_pixel_buffer(void *opaque, uint8_t *data) {
    (void)opaque;
    CVPixelBufferRelease((CVPixelBufferRef)data);
}

int le_encoder_encode_gpu_into(
    LeEncoder *enc, void *device, void *texture, int width, int height,
    int64_t pts_us, int force_keyframe, uint8_t *out_buf, size_t out_cap,
    const LePacketMeta **out_metas, size_t *out_count, size_t *required_bytes,
    char *err_buf, size_t err_cap
) {
    (void)device;
    if (!strstr(enc->backend, "_videotoolbox")) return 2;
    if (!enc->gpu_input || enc->out_w != width || enc->out_h != height) {
        if (encoder_try_init_ctx(enc, width, height, GPU_INPUT, NULL, err_buf, err_cap) < 0) return -1;
    }

    AVFrame *frame = enc->hw_frame;
    frame->format = AV_PIX_FMT_VIDEOTOOLBOX;
    frame->width = width;
    frame->height = height;
    frame->buf[0] = av_buffer_create(texture, sizeof(CVPixelBufferRef), release_pixel_buffer, NULL, AV_BUFFER_FLAG_READONLY);
    if (!frame->buf[0]) {
        set_av_err(err_buf, err_cap, "av_buffer_create", AVERROR(ENOMEM));
        return -1;
    }
    frame->data[3] = (uint8_t *)CVPixelBufferRetain(texture);
    int ret = encoder_drain(enc, pts_us, force_keyframe, out_buf, out_cap, out_metas, out_count, required_bytes, err_buf, err_cap);
    av_frame_unref(frame);
    return ret;
}
#elif defined(LIVEENGINE_OS_WINDOWS)
int le_encoder_encode_gpu_into(
    LeEncoder *enc,
    void *d3d11_device,
    void *d3d11_texture,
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
) {
    if (!enc || !d3d11_device || !d3d11_texture || width <= 0 || height <= 0) {
        set_err(err_buf, err_cap, "invalid D3D11 frame");
        return -1;
    }
    if (!strstr(enc->backend, "_nvenc") && !strstr(enc->backend, "_amf")) {
        return 2;
    }
    int dst_w = make_even(width);
    int dst_h = make_even(height);
    if (!enc->ctx || !enc->gpu_input || enc->d3d11_dev != d3d11_device ||
        enc->out_w != dst_w || enc->out_h != dst_h) {
        if (encoder_try_init_ctx(enc, dst_w, dst_h, GPU_INPUT, d3d11_device, err_buf, err_cap) < 0) {
            return -1;
        }
    }

    av_frame_unref(enc->hw_frame);
    int ret = av_hwframe_get_buffer(enc->ctx->hw_frames_ctx, enc->hw_frame, 0);
    if (ret < 0) {
        set_av_err(err_buf, err_cap, "d3d11va hwframe alloc failed", ret);
        return -1;
    }
    enc->hw_frame->color_primaries = AVCOL_PRI_BT709;
    enc->hw_frame->color_trc = AVCOL_TRC_BT709;
    enc->hw_frame->colorspace = AVCOL_SPC_BT709;
    enc->hw_frame->color_range = AVCOL_RANGE_MPEG;

    AVHWDeviceContext *hwdev = (AVHWDeviceContext *)enc->hw_device_ctx->data;
    AVD3D11VADeviceContext *d3d_hwctx = (AVD3D11VADeviceContext *)hwdev->hwctx;
    ID3D11Texture2D *dst_tex = (ID3D11Texture2D *)enc->hw_frame->data[0];
    UINT dst_slice = (UINT)(intptr_t)enc->hw_frame->data[1];
    ID3D11Texture2D *src_tex = (ID3D11Texture2D *)d3d11_texture;

    if (d3d_hwctx->lock) d3d_hwctx->lock(d3d_hwctx->lock_ctx);
    ID3D11DeviceContext_CopySubresourceRegion(
        d3d_hwctx->device_context,
        (ID3D11Resource *)dst_tex,
        dst_slice,
        0, 0, 0,
        (ID3D11Resource *)src_tex,
        0,
        NULL
    );
    if (d3d_hwctx->unlock) d3d_hwctx->unlock(d3d_hwctx->lock_ctx);

    return encoder_drain(enc, pts_us, force_keyframe, out_buf, out_cap, out_metas, out_count, required_bytes, err_buf, err_cap);
}
#endif

/* ---------------- Decoder ---------------- */

struct LeDecoder {
#ifdef LIVEENGINE_OS_WINDOWS
    LeShare *share;
    int share_texture;
#endif
    AVCodecContext *ctx;
    enum AVPixelFormat hw_pix_fmt;
    int require_hw;
    AVFrame *frame;
    AVFrame *sw_frame;
    AVPacket *pkt;
    struct SwsContext *sws;

    AVFrame *scratch;

    /* Reusable padded input packet buffer (avoids per-frame av_new_packet malloc). */
    uint8_t *in_buf;
    size_t in_cap;

    /* Pending decoded frame waiting for a larger caller buffer or Drain call. */
    const AVFrame *pending_src;
    int64_t pending_pts_us;
};

static enum AVPixelFormat get_hw_format(AVCodecContext *ctx, const enum AVPixelFormat *pix_fmts) {
    LeDecoder *dec = (LeDecoder *)ctx->opaque;
    if (dec && dec->hw_pix_fmt != AV_PIX_FMT_NONE) {
        for (const enum AVPixelFormat *p = pix_fmts; *p != AV_PIX_FMT_NONE; p++) {
            if (*p == dec->hw_pix_fmt) return *p;
        }
        if (dec->require_hw) return AV_PIX_FMT_NONE;
    }
    return pix_fmts[0];
}

static enum AVCodecID codec_id_from_name(const char *codec) {
    if (!codec) return AV_CODEC_ID_NONE;
    if (strcmp(codec, "H264") == 0) return AV_CODEC_ID_H264;
    if (strcmp(codec, "H265") == 0) return AV_CODEC_ID_HEVC;
    if (strcmp(codec, "AV1") == 0) return AV_CODEC_ID_AV1;
    if (strcmp(codec, "VP8") == 0) return AV_CODEC_ID_VP8;
    if (strcmp(codec, "VP9") == 0) return AV_CODEC_ID_VP9;
    return AV_CODEC_ID_NONE;
}

LeDecoder *le_decoder_open(
    const char *codec_name,
    const char *backend,
    char *err_buf,
    size_t err_cap
) {
    init_av_log_once();
    LeDecoder *dec = (LeDecoder *)calloc(1, sizeof(LeDecoder));
    if (!dec) {
        set_err(err_buf, err_cap, "out of memory");
        return NULL;
    }
    dec->hw_pix_fmt = AV_PIX_FMT_NONE;

    const AVCodec *codec = NULL;
    const char *hw_type_name = NULL;

    if (backend && backend[0]) {
        if (strstr(backend, "d3d11va")) hw_type_name = "d3d11va";
        else if (strstr(backend, "dxva2")) hw_type_name = "dxva2";
        else if (strstr(backend, "videotoolbox")) hw_type_name = "videotoolbox";
        else if (strstr(backend, "vaapi")) hw_type_name = "vaapi";
        else codec = avcodec_find_decoder_by_name(backend);
    }

    if (!codec) {
        enum AVCodecID cid = codec_id_from_name(codec_name);
        if (hw_type_name) {
            // The default AV1 decoder may be libdav1d, which has no hardware configs.
            codec = avcodec_find_decoder_by_name(avcodec_get_name(cid));
        } else if (cid == AV_CODEC_ID_AV1) {
            codec = avcodec_find_decoder_by_name("libdav1d");
        }
        if (!codec) codec = avcodec_find_decoder(cid);
    }
    if (!codec) {
        set_err(err_buf, err_cap, "decoder backend not found");
        free(dec);
        return NULL;
    }

    dec->ctx = avcodec_alloc_context3(codec);
    if (!dec->ctx) {
        set_err(err_buf, err_cap, "failed to allocate decoder context");
        free(dec);
        return NULL;
    }
    dec->ctx->max_pixels = 8192LL * 4320;
    dec->ctx->flags |= AV_CODEC_FLAG_LOW_DELAY;
    dec->ctx->thread_count = 2;
    dec->ctx->thread_type = FF_THREAD_SLICE;

    if (hw_type_name) {
        enum AVHWDeviceType type = av_hwdevice_find_type_by_name(hw_type_name);
        if (type == AV_HWDEVICE_TYPE_NONE) {
            set_err(err_buf, err_cap, "hwaccel type unsupported");
            le_decoder_close(dec);
            return NULL;
        }
        dec->hw_pix_fmt = hw_format(codec, type);
        if (dec->hw_pix_fmt == AV_PIX_FMT_NONE) {
            set_err(err_buf, err_cap, "decoder does not support requested hwaccel");
            le_decoder_close(dec);
            return NULL;
        }
        int ret = create_device(&dec->ctx->hw_device_ctx, type);
        if (ret < 0) {
            set_av_err(err_buf, err_cap, "hwdevice init failed", ret);
            le_decoder_close(dec);
            return NULL;
        }
        dec->ctx->opaque = dec;
        dec->ctx->get_format = get_hw_format;
    }

    int ret = avcodec_open2(dec->ctx, codec, NULL);
    if (ret < 0) {
        set_av_err(err_buf, err_cap, "avcodec_open2 decoder failed", ret);
        le_decoder_close(dec);
        return NULL;
    }

    dec->frame = av_frame_alloc();
    dec->sw_frame = av_frame_alloc();
    dec->pkt = av_packet_alloc();
    if (!dec->frame || !dec->sw_frame || !dec->pkt) {
        set_err(err_buf, err_cap, "failed to allocate decoder buffers");
        le_decoder_close(dec);
        return NULL;
    }
    return dec;
}

void le_decoder_set_share_texture(LeDecoder *dec, int enabled) {
#ifdef LIVEENGINE_OS_WINDOWS
    dec->share_texture = enabled;
    if (!enabled) {
        le_share_close(dec->share);
        dec->share = NULL;
    }
#else
    (void)dec;
    (void)enabled;
#endif
}

void le_decoder_close(LeDecoder *dec) {
    if (!dec) return;
#ifdef LIVEENGINE_OS_WINDOWS
    le_share_close(dec->share);
#endif
    if (dec->sws) sws_freeContext(dec->sws);
    av_frame_free(&dec->scratch);
    if (dec->frame) av_frame_free(&dec->frame);
    if (dec->sw_frame) av_frame_free(&dec->sw_frame);
    if (dec->pkt) av_packet_free(&dec->pkt);
    if (dec->ctx) avcodec_free_context(&dec->ctx);
    av_free(dec->in_buf);
    free(dec);
}

static int frame_matrix(const AVFrame *f) {
    switch (f->colorspace) {
        case AVCOL_SPC_BT470BG:
        case AVCOL_SPC_SMPTE170M:
            return 0; /* bt601 */
        case AVCOL_SPC_BT2020_NCL:
        case AVCOL_SPC_BT2020_CL:
            return 2; /* bt2020 */
        default:
            return 1; /* bt709 */
    }
}

static int copy_frame_into_buf(
    LeDecoder *dec,
    const AVFrame *src,
    int64_t pts_us,
    uint8_t *dst,
    size_t dst_cap,
    LeYuvFrameMeta *out,
    char *err_buf,
    size_t err_cap
) {
    memset(out, 0, sizeof(*out));
    int w = src->width;
    int h = src->height;
    if (w <= 0 || h <= 0) {
        set_err(err_buf, err_cap, "invalid decoded frame dimensions");
        return -1;
    }
    int cw = (w + 1) / 2;
    int ch = (h + 1) / 2;

    int is_nv12 = src->format == AV_PIX_FMT_NV12;
    int y_stride = w;
    int u_stride = is_nv12 ? 2 * cw : cw;
    int v_stride = is_nv12 ? 0 : cw;
    size_t y_len = (size_t)w * (size_t)h;
    size_t u_len = (size_t)u_stride * (size_t)ch;
    size_t v_len = (size_t)v_stride * (size_t)ch;
    size_t total = y_len + u_len + v_len;

    out->is_nv12 = is_nv12;
    out->width = w;
    out->height = h;
    out->y_stride = y_stride;
    out->u_stride = u_stride;
    out->v_stride = v_stride;
    out->y_len = y_len;
    out->u_len = u_len;
    out->v_len = v_len;
    out->matrix = frame_matrix(src);
    out->full_range = (src->color_range == AVCOL_RANGE_JPEG || src->format == AV_PIX_FMT_YUVJ420P) ? 1 : 0;
    out->pts_us = src->pts != AV_NOPTS_VALUE ? src->pts : pts_us;

    if (!dst || dst_cap < total) {
        out->has_frame = 0;
        out->required_bytes = total;
        dec->pending_src = src;
        dec->pending_pts_us = pts_us;
        return 2;
    }

    uint8_t *planes[4] = { dst, dst + y_len, v_len ? dst + y_len + u_len : NULL, NULL };
    int strides[4] = { y_stride, u_stride, v_stride, 0 };
    const uint8_t *input[4] = { src->data[0], src->data[1], src->data[2], src->data[3] };
    if (is_nv12 || src->format == AV_PIX_FMT_YUV420P || src->format == AV_PIX_FMT_YUVJ420P) {
        av_image_copy(planes, strides, input, src->linesize, src->format, w, h);
    } else {
        dec->sws = sws_getCachedContext(dec->sws, w, h, src->format, w, h, AV_PIX_FMT_YUV420P, SWS_BILINEAR, NULL, NULL, NULL);
        if (!dec->sws || scale_i420(dec->sws, &dec->scratch, input, src->linesize, h,
                                      planes, strides, w, h) != h) {
            set_err(err_buf, err_cap, "failed to convert decoded frame");
            return -1;
        }
    }
    dec->pending_src = NULL;
    out->has_frame = 1;
    out->required_bytes = 0;
    return 1;
}

#ifdef LIVEENGINE_OS_WINDOWS
static int share_decoded_frame(LeDecoder *dec, int64_t pts_us, LeYuvFrameMeta *out) {
    const AVFrame *src = dec->frame;
    if (!dec->share_texture || src->format != AV_PIX_FMT_D3D11 || !src->hw_frames_ctx ||
        src->crop_left || src->crop_top || src->crop_right || src->crop_bottom ||
        (src->flags & AV_FRAME_FLAG_INTERLACED) || src->colorspace == AVCOL_SPC_BT2020_CL ||
        src->color_trc == AVCOL_TRC_SMPTE2084 || src->color_trc == AVCOL_TRC_ARIB_STD_B67)
        return 0;

    AVHWFramesContext *frames = (AVHWFramesContext *)src->hw_frames_ctx->data;
    AVD3D11VADeviceContext *dev = frames->device_ctx->hwctx;
    *out = (LeYuvFrameMeta){
        .width = src->width, .height = src->height,
        .matrix = frame_matrix(src), .full_range = src->color_range == AVCOL_RANGE_JPEG,
        .pts_us = src->pts != AV_NOPTS_VALUE ? src->pts : pts_us,
    };
    dev->lock(dev->lock_ctx);
    int ok = le_share_nv12(&dec->share, src->data[0], (uintptr_t)src->data[1], out);
    dev->unlock(dev->lock_ctx);
    return ok;
}
#endif

static int decoder_receive_next(
    LeDecoder *dec,
    int64_t pts_us,
    uint8_t *dst,
    size_t dst_cap,
    LeYuvFrameMeta *out,
    char *err_buf,
    size_t err_cap
) {
    if (dec->pending_src) {
        return copy_frame_into_buf(dec, dec->pending_src, dec->pending_pts_us, dst, dst_cap, out, err_buf, err_cap);
    }
    av_frame_unref(dec->frame);
    int ret = avcodec_receive_frame(dec->ctx, dec->frame);
    if (ret == AVERROR(EAGAIN) || ret == AVERROR_EOF) {
        memset(out, 0, sizeof(*out));
        return 0;
    }
    if (ret < 0) {
        set_av_err(err_buf, err_cap, "avcodec_receive_frame failed", ret);
        return -1;
    }
    const AVFrame *src = dec->frame;
    uint32_t shared_error = 0;
    if (dec->hw_pix_fmt != AV_PIX_FMT_NONE && dec->frame->format == dec->hw_pix_fmt) {
#ifdef LIVEENGINE_OS_WINDOWS
        if (share_decoded_frame(dec, pts_us, out)) return 1;
        shared_error = out->shared_error;
        if (shared_error) le_decoder_set_share_texture(dec, 0);
#endif
        av_frame_unref(dec->sw_frame);
        ret = av_hwframe_transfer_data(dec->sw_frame, dec->frame, 0);
        if (ret < 0) {
            set_av_err(err_buf, err_cap, "av_hwframe_transfer_data failed", ret);
            return -1;
        }
        dec->sw_frame->pts = dec->frame->pts;
        dec->sw_frame->colorspace = dec->frame->colorspace;
        dec->sw_frame->color_range = dec->frame->color_range;
        src = dec->sw_frame;
    }
    ret = copy_frame_into_buf(dec, src, pts_us, dst, dst_cap, out, err_buf, err_cap);
    out->shared_error = shared_error;
    return ret;
}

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
) {
    memset(out, 0, sizeof(*out));
    if (!dec || !data || size == 0) return 0;
    if (size > INT_MAX - AV_INPUT_BUFFER_PADDING_SIZE) {
        set_err(err_buf, err_cap, "encoded video packet too large");
        return -1;
    }
    dec->pending_src = NULL;

    size_t need = size + AV_INPUT_BUFFER_PADDING_SIZE;
    if (need > dec->in_cap) {
        size_t next_cap = dec->in_cap ? dec->in_cap * 2 : 64 * 1024;
        while (next_cap < need) next_cap *= 2;
        uint8_t *next = (uint8_t *)av_realloc(dec->in_buf, next_cap);
        if (!next) {
            set_err(err_buf, err_cap, "out of memory");
            return -1;
        }
        dec->in_buf = next;
        dec->in_cap = next_cap;
    }
    memcpy(dec->in_buf, data, size);
    memset(dec->in_buf + size, 0, AV_INPUT_BUFFER_PADDING_SIZE);

    av_packet_unref(dec->pkt);
    dec->pkt->data = dec->in_buf;
    dec->pkt->size = (int)size;
    dec->pkt->pts = pts_us;
    dec->pkt->dts = pts_us;

    int ret = avcodec_send_packet(dec->ctx, dec->pkt);
    dec->pkt->data = NULL;
    dec->pkt->size = 0;
    if (ret < 0) {
        set_av_err(err_buf, err_cap, "avcodec_send_packet failed", ret);
        return -1;
    }
    dec->pending_pts_us = pts_us;
    return decoder_receive_next(dec, pts_us, dst, dst_cap, out, err_buf, err_cap);
}

int le_probe_decoder(const char *codec, const char *backend, const uint8_t *data, size_t size) {
#ifdef LIVEENGINE_OS_MACOS
    // VideoToolbox permits software HEVC even with a hardware pixel format.
    if (!strcmp(codec, "H265") && !VTIsHardwareDecodeSupported(kCMVideoCodecType_HEVC)) return 0;
#endif
    LeDecoder *dec = le_decoder_open(codec, backend, NULL, 0);
    if (!dec) return 0;
    dec->require_hw = 1;
    // A zero-sized destination keeps the transferred frame in pending_src.
    LeYuvFrameMeta out;
    int ret = le_decoder_decode_into(dec, data, size, 0, NULL, 0, &out, NULL, 0);
    if (ret == 0 && avcodec_send_packet(dec->ctx, NULL) == 0)
        ret = decoder_receive_next(dec, 0, NULL, 0, &out, NULL, 0);
    int ok = ret == 2 && dec->pending_src == dec->sw_frame && out.width == 256 && out.height == 144;
    le_decoder_close(dec);
    return ok;
}

int le_decoder_drain_into(
    LeDecoder *dec,
    uint8_t *dst,
    size_t dst_cap,
    LeYuvFrameMeta *out,
    char *err_buf,
    size_t err_cap
) {
    memset(out, 0, sizeof(*out));
    if (!dec) {
        set_err(err_buf, err_cap, "decoder closed");
        return -1;
    }
    return decoder_receive_next(dec, dec->pending_pts_us, dst, dst_cap, out, err_buf, err_cap);
}

/* ---------------- Persistent V4L2 MJPEG / YUYV Converters ---------------- */

typedef struct LeMjpegDecoder {
    AVCodecContext *ctx;
    AVPacket *pkt;
    AVFrame *frame;
    struct SwsContext *sws;
    int sws_w;
    int sws_h;
    int sws_fmt;
    uint8_t *in_buf;
    size_t in_cap;
    uint8_t *bgra;
    size_t bgra_cap;
} LeMjpegDecoder;

void *le_mjpeg_open(void) {
    init_av_log_once();
    const AVCodec *codec = avcodec_find_decoder(AV_CODEC_ID_MJPEG);
    if (!codec) return NULL;
    LeMjpegDecoder *d = (LeMjpegDecoder *)calloc(1, sizeof(LeMjpegDecoder));
    if (!d) return NULL;
    d->ctx = avcodec_alloc_context3(codec);
    d->pkt = av_packet_alloc();
    d->frame = av_frame_alloc();
    d->sws_fmt = AV_PIX_FMT_NONE;
    if (!d->ctx || !d->pkt || !d->frame) {
        le_mjpeg_close(d);
        return NULL;
    }
    d->ctx->max_pixels = 8192LL * 4320;
    if (avcodec_open2(d->ctx, codec, NULL) < 0) {
        le_mjpeg_close(d);
        return NULL;
    }
    return d;
}

int le_mjpeg_decode(
    void *raw_ctx,
    const uint8_t *jpeg,
    size_t jpeg_len,
    uint8_t **out_bgra,
    int *out_w,
    int *out_h
) {
    *out_bgra = NULL;
    *out_w = 0;
    *out_h = 0;
    LeMjpegDecoder *d = (LeMjpegDecoder *)raw_ctx;
    if (!d || !jpeg || jpeg_len == 0 || jpeg_len > INT_MAX - AV_INPUT_BUFFER_PADDING_SIZE) return -1;

    size_t need = jpeg_len + AV_INPUT_BUFFER_PADDING_SIZE;
    if (need > d->in_cap) {
        uint8_t *next = (uint8_t *)av_realloc(d->in_buf, need);
        if (!next) return -1;
        d->in_buf = next;
        d->in_cap = need;
    }
    memcpy(d->in_buf, jpeg, jpeg_len);
    memset(d->in_buf + jpeg_len, 0, AV_INPUT_BUFFER_PADDING_SIZE);

    av_packet_unref(d->pkt);
    d->pkt->data = d->in_buf;
    d->pkt->size = (int)jpeg_len;
    int rc = avcodec_send_packet(d->ctx, d->pkt);
    d->pkt->data = NULL;
    d->pkt->size = 0;
    if (rc < 0) return -1;

    av_frame_unref(d->frame);
    if (avcodec_receive_frame(d->ctx, d->frame) < 0) return -1;

    int w = d->frame->width;
    int h = d->frame->height;
    int fmt = d->frame->format;
    if (!d->sws || d->sws_w != w || d->sws_h != h || d->sws_fmt != fmt) {
        if (d->sws) sws_freeContext(d->sws);
        d->sws = sws_getContext(w, h, (enum AVPixelFormat)fmt, w, h, AV_PIX_FMT_BGRA, SWS_BILINEAR, NULL, NULL, NULL);
        if (!d->sws) return -1;
        d->sws_w = w;
        d->sws_h = h;
        d->sws_fmt = fmt;
    }

    size_t bytes = (size_t)w * (size_t)h * 4;
    if (bytes + AV_INPUT_BUFFER_PADDING_SIZE > d->bgra_cap) {
        uint8_t *next = (uint8_t *)realloc(d->bgra, bytes + AV_INPUT_BUFFER_PADDING_SIZE);
        if (!next) return -1;
        d->bgra = next;
        d->bgra_cap = bytes + AV_INPUT_BUFFER_PADDING_SIZE;
    }
    uint8_t *dst_p[4] = { d->bgra, NULL, NULL, NULL };
    int dst_s[4] = { w * 4, 0, 0, 0 };
    if (sws_scale(d->sws, (const uint8_t *const *)d->frame->data, d->frame->linesize, 0, h, dst_p, dst_s) != h) {
        return -1;
    }
    *out_bgra = d->bgra;
    *out_w = w;
    *out_h = h;
    return 0;
}

void le_mjpeg_close(void *raw_ctx) {
    LeMjpegDecoder *d = (LeMjpegDecoder *)raw_ctx;
    if (!d) return;
    if (d->sws) sws_freeContext(d->sws);
    if (d->frame) av_frame_free(&d->frame);
    if (d->pkt) av_packet_free(&d->pkt);
    if (d->ctx) avcodec_free_context(&d->ctx);
    av_free(d->in_buf);
    free(d->bgra);
    free(d);
}

#if defined(LIVEENGINE_OS_LINUX)
typedef struct LeYuyvConverter {
    struct SwsContext *sws;
    uint8_t *bgra;
    size_t bgra_cap;
} LeYuyvConverter;

void *le_yuyv_open(int w, int h, int bt709, int full_range) {
    LeYuyvConverter *c = (LeYuyvConverter *)calloc(1, sizeof(LeYuyvConverter));
    if (!c) return NULL;
    c->sws = sws_getContext(w, h, AV_PIX_FMT_YUYV422, w, h, AV_PIX_FMT_BGRA, SWS_BILINEAR, NULL, NULL, NULL);
    const int *coeff = sws_getCoefficients(bt709 ? SWS_CS_ITU709 : SWS_CS_ITU601);
    if (c->sws && sws_setColorspaceDetails(c->sws, coeff, full_range, coeff, 1, 0, 1 << 16, 1 << 16) >= 0) {
        return c;
    }
    le_yuyv_close(c);
    return NULL;
}

int le_yuyv_convert(void *raw_ctx, const uint8_t *src, int stride, int w, int h, uint8_t **out) {
    LeYuyvConverter *c = (LeYuyvConverter *)raw_ctx;
    if (!c || !c->sws) return -1;
    size_t size = (size_t)w * (size_t)h * 4 + AV_INPUT_BUFFER_PADDING_SIZE;
    if (size > c->bgra_cap) {
        uint8_t *next = (uint8_t *)realloc(c->bgra, size);
        if (!next) return -1;
        c->bgra = next;
        c->bgra_cap = size;
    }
    const uint8_t *planes[4] = { src, NULL, NULL, NULL };
    int strides[4] = { stride, 0, 0, 0 };
    uint8_t *dst[4] = { c->bgra, NULL, NULL, NULL };
    int pitches[4] = { w * 4, 0, 0, 0 };
    if (sws_scale(c->sws, planes, strides, 0, h, dst, pitches) == h) {
        *out = c->bgra;
        return 0;
    }
    return -1;
}

void le_yuyv_close(void *raw_ctx) {
    LeYuyvConverter *c = (LeYuyvConverter *)raw_ctx;
    if (!c) return;
    if (c->sws) sws_freeContext(c->sws);
    free(c->bgra);
    free(c);
}
#endif
