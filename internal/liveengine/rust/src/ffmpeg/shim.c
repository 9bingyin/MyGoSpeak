#include "shim.h"

#include <limits.h>

#include <libavcodec/avcodec.h>
#include <libavcodec/bsf.h>
#include <libavutil/error.h>
#include <libavutil/hwcontext.h>
#include <libavutil/imgutils.h>
#include <libavutil/log.h>
#include <libavutil/opt.h>
#include <libavutil/pixdesc.h>
#include <libswscale/swscale.h>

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

int le_has_hw_type(const char *hw_name) {
    init_av_log_once();
    if (!hw_name || !hw_name[0]) return 0;
    return av_hwdevice_find_type_by_name(hw_name) != AV_HWDEVICE_TYPE_NONE ? 1 : 0;
}

int le_probe_vaapi_available(void) {
#ifdef LIVEENGINE_OS_LINUX
    init_av_log_once();
    enum AVHWDeviceType type = av_hwdevice_find_type_by_name("vaapi");
    if (type == AV_HWDEVICE_TYPE_NONE) return 0;
    AVBufferRef *dev = NULL;
    int ret = av_hwdevice_ctx_create(&dev, type, NULL, NULL, 0);
    if (ret < 0 || !dev) {
        ret = av_hwdevice_ctx_create(&dev, type, "/dev/dri/renderD128", NULL, 0);
    }
    if (ret >= 0 && dev) {
        av_buffer_unref(&dev);
        return 1;
    }
    return 0;
#else
    return 0;
#endif
}

struct LeEncoder {
    char codec[16];
    char backend[64];
    AVBSFContext *filter;
    int out_w;
    int out_h;
    int fps;
    int kbps;
    int use_vaapi;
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

};

// FFmpeg owns length-prefix parsing, parameter-set conversion and packet allocation.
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

static void encoder_destroy_ctx(LeEncoder *enc) {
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
    enc->sws_src_w = 0;
    enc->sws_src_h = 0;
    enc->sws_src_fmt = AV_PIX_FMT_NONE;
}

static int encoder_try_init_ctx(LeEncoder *enc, int w, int h, int mf_hw, char *err_buf, size_t err_cap) {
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

    enc->ctx->width = w;
    enc->ctx->height = h;
    enc->ctx->time_base = (AVRational){1, 1000000};
    enc->ctx->framerate = (AVRational){enc->fps > 0 ? enc->fps : 30, 1};
    enc->ctx->bit_rate = (int64_t)enc->kbps * 1000;
    enc->ctx->rc_max_rate = (int64_t)enc->kbps * 1200;
    enc->ctx->rc_buffer_size = (int64_t)enc->kbps * 1000;
    enc->ctx->gop_size = enc->fps > 0 ? enc->fps * 2 : 60;
    enc->ctx->max_b_frames = 0;
    enc->ctx->flags |= AV_CODEC_FLAG_LOW_DELAY;
    enc->ctx->color_primaries = AVCOL_PRI_BT709;
    enc->ctx->color_trc = AVCOL_TRC_BT709;
    enc->ctx->colorspace = AVCOL_SPC_BT709;
    enc->ctx->color_range = AVCOL_RANGE_MPEG;

    enc->use_vaapi = strstr(enc->backend, "_vaapi") != NULL ? 1 : 0;
    enc->sw_fmt = AV_PIX_FMT_YUV420P;

    if (enc->use_vaapi) {
        enc->sw_fmt = AV_PIX_FMT_NV12;
        enc->ctx->pix_fmt = AV_PIX_FMT_VAAPI;
        int ret = av_hwdevice_ctx_create(&enc->hw_device_ctx, AV_HWDEVICE_TYPE_VAAPI, NULL, NULL, 0);
        if (ret < 0) {
            ret = av_hwdevice_ctx_create(&enc->hw_device_ctx, AV_HWDEVICE_TYPE_VAAPI, "/dev/dri/renderD128", NULL, 0);
        }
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
        av_opt_set(enc->ctx->priv_data, "preset", "p1", 0);
        av_opt_set(enc->ctx->priv_data, "tune", "ull", 0);
        av_opt_set(enc->ctx->priv_data, "zerolatency", "1", 0);
        av_opt_set(enc->ctx->priv_data, "rc", "cbr", 0);
        av_opt_set_int(enc->ctx->priv_data, "forced-idr", 1, 0);
        if (strcmp(enc->codec, "H264") == 0) {
            av_opt_set(enc->ctx->priv_data, "profile", "high", 0);
        }
    } else if (strstr(enc->backend, "_amf")) {
        av_opt_set(enc->ctx->priv_data, "usage", "ultralowlatency", 0);
        av_opt_set(enc->ctx->priv_data, "quality", "speed", 0);
        av_opt_set(enc->ctx->priv_data, "rc", "cbr", 0);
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
        av_opt_set_int(enc->ctx->priv_data, "hw_encoding", mf_hw, 0);
        av_opt_set(enc->ctx->priv_data, "rate_control", "cbr", 0);
        av_opt_set(enc->ctx->priv_data, "scenario", "live_streaming", 0);
    } else if (strstr(enc->backend, "_qsv")) {
        av_opt_set(enc->ctx->priv_data, "preset", "veryfast", 0);
        av_opt_set_int(enc->ctx->priv_data, "async_depth", 1, 0);
    } else if (strstr(enc->backend, "_videotoolbox")) {
        av_opt_set_int(enc->ctx->priv_data, "realtime", 1, 0);
    } else if (strstr(enc->backend, "_vaapi")) {
        av_opt_set(enc->ctx->priv_data, "rc_mode", "CBR", 0);
        av_opt_set_int(enc->ctx->priv_data, "async_depth", 1, 0);
    } else if (strcmp(enc->backend, "libopenh264") == 0) {
        av_opt_set_int(enc->ctx->priv_data, "allow_skip_frames", 0, 0);
    } else if (!strcmp(enc->backend, "libx264") || !strcmp(enc->backend, "libx265")) {
        av_opt_set(enc->ctx->priv_data, "preset", "ultrafast", 0);
        av_opt_set(enc->ctx->priv_data, "tune", "zerolatency", 0);
        av_opt_set_int(enc->ctx->priv_data, "forced-idr", 1, 0);
        const char *params = !strcmp(enc->backend, "libx264") ? "x264-params" : "x265-params";
        av_opt_set(enc->ctx->priv_data, params, "repeat-headers=1", 0);
    } else if (!strcmp(enc->backend, "libsvtav1")) {
        // SVT's low-delay prediction structure requires CBR.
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
        set_av_err(err_buf, err_cap, "avcodec_open2 encoder failed", ret);
        encoder_destroy_ctx(enc);
        return -1;
    }

    enc->sw_frame = av_frame_alloc();
    enc->pkt = av_packet_alloc();
    if (!enc->sw_frame || !enc->pkt) {
        set_err(err_buf, err_cap, "failed to allocate frame/packet");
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

    if (enc->use_vaapi) {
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
    if (strstr(enc->backend, "_mf") && encoder_try_init_ctx(enc, w, h, 1, err_buf, err_cap) == 0) {
        return 0;
    }
    return encoder_try_init_ctx(enc, w, h, 0, err_buf, err_cap);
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
    free(enc);
}

static int ensure_encoder_size(LeEncoder *enc, int src_w, int src_h, char *err_buf, size_t err_cap) {
    int dst_w = make_even(src_w);
    int dst_h = make_even(src_h);
    if (!enc->ctx || enc->out_w != dst_w || enc->out_h != dst_h) {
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

static int encoder_drain(LeEncoder *enc, int64_t pts_us, int force_keyframe, LePacketList *out, char *err_buf, size_t err_cap) {
    out->items = NULL;
    out->count = 0;

    AVFrame *send_frame = enc->sw_frame;
    if (enc->use_vaapi) {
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

    size_t cap = 0;
    while (1) {
        av_packet_unref(enc->pkt);
        ret = avcodec_receive_packet(enc->ctx, enc->pkt);
        if (ret == AVERROR(EAGAIN) || ret == AVERROR_EOF) {
            break;
        }
        if (ret < 0) {
            le_packet_list_free(out);
            set_av_err(err_buf, err_cap, "avcodec_receive_packet failed", ret);
            return -1;
        }
        if (out->count == cap) {
            size_t next_cap = cap ? cap * 2 : 4;
            LePacketOut *next = (LePacketOut *)realloc(out->items, next_cap * sizeof(LePacketOut));
            if (!next) {
                le_packet_list_free(out);
                set_err(err_buf, err_cap, "out of memory");
                return -1;
            }
            out->items = next;
            cap = next_cap;
        }

        if (enc->filter) {
            ret = av_bsf_send_packet(enc->filter, enc->pkt);
            if (ret >= 0) ret = av_bsf_receive_packet(enc->filter, enc->pkt);
            if (ret < 0) {
                le_packet_list_free(out);
                set_av_err(err_buf, err_cap, "filter encoded packet", ret);
                return -1;
            }
        }
        size_t total = (size_t)enc->pkt->size;
        uint8_t *buf = malloc(total);
        if (!buf) {
            le_packet_list_free(out);
            set_err(err_buf, err_cap, "out of memory");
            return -1;
        }
        memcpy(buf, enc->pkt->data, total);
        LePacketOut *item = &out->items[out->count++];
        item->data = buf;
        item->size = total;
        item->pts_us = enc->pkt->pts != AV_NOPTS_VALUE ? enc->pkt->pts : pts_us;
        item->keyframe = (enc->pkt->flags & AV_PKT_FLAG_KEY) != 0;
    }
    return 0;
}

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
) {
    if (!enc || !data || width <= 0 || height <= 0 || stride < 0 || width > stride / 4) {
        set_err(err_buf, err_cap, "invalid BGRA frame");
        return -1;
    }
    int prev_w = enc->out_w, prev_h = enc->out_h;
    if (ensure_encoder_size(enc, width, height, err_buf, err_cap) < 0) return -1;
    if (prev_w != enc->out_w || prev_h != enc->out_h) force_keyframe = 1;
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
    return encoder_drain(enc, pts_us, force_keyframe, out, err_buf, err_cap);
}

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
) {
    if (!enc || !y || !u || !v || width <= 0 || height <= 0) {
        set_err(err_buf, err_cap, "invalid I420 frame");
        return -1;
    }
    int prev_w = enc->out_w, prev_h = enc->out_h;
    if (ensure_encoder_size(enc, width, height, err_buf, err_cap) < 0) return -1;
    if (prev_w != enc->out_w || prev_h != enc->out_h) force_keyframe = 1;
    if (av_frame_make_writable(enc->sw_frame) < 0) {
        set_err(err_buf, err_cap, "av_frame_make_writable failed");
        return -1;
    }
    const uint8_t *src_slices[4] = { y, u, v, NULL };
    int src_strides[4] = { y_stride, u_stride, v_stride, 0 };
    if (enc->sw_fmt == AV_PIX_FMT_YUV420P && width == enc->out_w && height == enc->out_h) {
        av_image_copy(enc->sw_frame->data, enc->sw_frame->linesize, src_slices, src_strides, AV_PIX_FMT_YUV420P, width, height);
    } else if (ensure_sws(enc, width, height, AV_PIX_FMT_YUV420P) < 0 ||
               sws_scale(enc->sws, src_slices, src_strides, 0, height, enc->sw_frame->data, enc->sw_frame->linesize) != enc->out_h) {
        set_err(err_buf, err_cap, "I420 conversion failed");
        return -1;
    }
    return encoder_drain(enc, pts_us, force_keyframe, out, err_buf, err_cap);
}

void le_packet_list_free(LePacketList *list) {
    if (!list) return;
    for (size_t i = 0; i < list->count; i++) {
        free(list->items[i].data);
    }
    free(list->items);
    list->items = NULL;
    list->count = 0;
}

/* ---------------- Decoder ---------------- */

struct LeDecoder {
    AVCodecContext *ctx;
    AVBufferRef *hw_device_ctx;
    enum AVPixelFormat hw_pix_fmt;
    AVFrame *frame;
    AVFrame *sw_frame;
    AVPacket *pkt;
    struct SwsContext *sws;
};

static enum AVPixelFormat get_hw_format(AVCodecContext *ctx, const enum AVPixelFormat *pix_fmts) {
    LeDecoder *dec = (LeDecoder *)ctx->opaque;
    if (dec && dec->hw_pix_fmt != AV_PIX_FMT_NONE) {
        for (const enum AVPixelFormat *p = pix_fmts; *p != AV_PIX_FMT_NONE; p++) {
            if (*p == dec->hw_pix_fmt) return *p;
        }
    }
    return pix_fmts[0];
}

static enum AVCodecID codec_id_from_name(const char *codec) {
    if (!codec) return AV_CODEC_ID_NONE;
    if (strcmp(codec, "H264") == 0) return AV_CODEC_ID_H264;
    if (strcmp(codec, "H265") == 0) return AV_CODEC_ID_HEVC;
    if (strcmp(codec, "AV1") == 0) return AV_CODEC_ID_AV1;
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
        if (cid == AV_CODEC_ID_AV1 && !hw_type_name) {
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
    dec->ctx->flags2 |= AV_CODEC_FLAG2_FAST;
    dec->ctx->thread_count = 2;
    dec->ctx->thread_type = FF_THREAD_SLICE;

    if (hw_type_name) {
        enum AVHWDeviceType type = av_hwdevice_find_type_by_name(hw_type_name);
        if (type == AV_HWDEVICE_TYPE_NONE) {
            set_err(err_buf, err_cap, "hwaccel type unsupported");
            le_decoder_close(dec);
            return NULL;
        }
        for (int i = 0;; i++) {
            const AVCodecHWConfig *cfg = avcodec_get_hw_config(codec, i);
            if (!cfg) break;
            if ((cfg->methods & AV_CODEC_HW_CONFIG_METHOD_HW_DEVICE_CTX) && cfg->device_type == type) {
                dec->hw_pix_fmt = cfg->pix_fmt;
                break;
            }
        }
        if (dec->hw_pix_fmt == AV_PIX_FMT_NONE) {
            set_err(err_buf, err_cap, "decoder does not support requested hwaccel");
            le_decoder_close(dec);
            return NULL;
        }
        int ret = av_hwdevice_ctx_create(&dec->hw_device_ctx, type, NULL, NULL, 0);
        if (ret < 0 && strcmp(hw_type_name, "vaapi") == 0) {
            ret = av_hwdevice_ctx_create(&dec->hw_device_ctx, type, "/dev/dri/renderD128", NULL, 0);
        }
        if (ret < 0) {
            set_av_err(err_buf, err_cap, "hwdevice init failed", ret);
            le_decoder_close(dec);
            return NULL;
        }
        dec->ctx->hw_device_ctx = av_buffer_ref(dec->hw_device_ctx);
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

void le_decoder_close(LeDecoder *dec) {
    if (!dec) return;
    if (dec->sws) sws_freeContext(dec->sws);
    if (dec->frame) av_frame_free(&dec->frame);
    if (dec->sw_frame) av_frame_free(&dec->sw_frame);
    if (dec->pkt) av_packet_free(&dec->pkt);
    if (dec->ctx) avcodec_free_context(&dec->ctx);
    if (dec->hw_device_ctx) av_buffer_unref(&dec->hw_device_ctx);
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

static int copy_frame_to_yuv_out(LeDecoder *dec, const AVFrame *src, int64_t pts_us, LeYuvFrameOut *dst) {
    memset(dst, 0, sizeof(*dst));
    int w = src->width;
    int h = src->height;
    if (w <= 0 || h <= 0) return -1;
    int cw = (w + 1) / 2;
    int ch = (h + 1) / 2;

    dst->width = w;
    dst->height = h;
    dst->matrix = frame_matrix(src);
    dst->full_range = (src->color_range == AVCOL_RANGE_JPEG) ? 1 : 0;
    dst->pts_us = src->pts != AV_NOPTS_VALUE ? src->pts : pts_us;

    dst->is_nv12 = src->format == AV_PIX_FMT_NV12;
    dst->y_stride = w;
    dst->u_stride = dst->is_nv12 ? 2 * cw : cw;
    dst->v_stride = dst->is_nv12 ? 0 : cw;
    dst->y_len = (size_t)w * h;
    dst->u_len = (size_t)dst->u_stride * ch;
    dst->v_len = (size_t)dst->v_stride * ch;
    dst->y = malloc(dst->y_len + AV_INPUT_BUFFER_PADDING_SIZE);
    dst->u = malloc(dst->u_len + AV_INPUT_BUFFER_PADDING_SIZE);
    if (dst->v_len) dst->v = malloc(dst->v_len + AV_INPUT_BUFFER_PADDING_SIZE);
    if (!dst->y || !dst->u || (dst->v_len && !dst->v)) goto fail;

    uint8_t *planes[4] = { dst->y, dst->u, dst->v, NULL };
    int strides[4] = { dst->y_stride, dst->u_stride, dst->v_stride, 0 };
    const uint8_t *input[4] = { src->data[0], src->data[1], src->data[2], src->data[3] };
    if (dst->is_nv12 || src->format == AV_PIX_FMT_YUV420P || src->format == AV_PIX_FMT_YUVJ420P) {
        if (src->format == AV_PIX_FMT_YUVJ420P) dst->full_range = 1;
        av_image_copy(planes, strides, input, src->linesize, src->format, w, h);
    } else {
        dec->sws = sws_getCachedContext(dec->sws, w, h, src->format, w, h, AV_PIX_FMT_YUV420P, SWS_BILINEAR, NULL, NULL, NULL);
        if (!dec->sws || sws_scale(dec->sws, input, src->linesize, 0, h, planes, strides) != h) goto fail;
    }
    return 0;
fail:
    le_yuv_frame_free(dst);
    return -1;
}

int le_decoder_decode(
    LeDecoder *dec,
    const uint8_t *data,
    size_t size,
    int64_t pts_us,
    LeYuvList *out,
    char *err_buf,
    size_t err_cap
) {
    out->items = NULL;
    out->count = 0;
    if (!dec || !data || size == 0) return 0;
    if (size > INT_MAX - AV_INPUT_BUFFER_PADDING_SIZE) {
        set_err(err_buf, err_cap, "encoded video packet too large");
        return -1;
    }

    av_packet_unref(dec->pkt);
    if (av_new_packet(dec->pkt, (int)size) < 0) {
        set_err(err_buf, err_cap, "out of memory");
        return -1;
    }
    memcpy(dec->pkt->data, data, size);
    dec->pkt->pts = pts_us;
    dec->pkt->dts = pts_us;

    int ret = avcodec_send_packet(dec->ctx, dec->pkt);
    if (ret < 0) {
        set_av_err(err_buf, err_cap, "avcodec_send_packet failed", ret);
        return -1;
    }

    size_t cap = 0;
    while (1) {
        av_frame_unref(dec->frame);
        ret = avcodec_receive_frame(dec->ctx, dec->frame);
        if (ret == AVERROR(EAGAIN) || ret == AVERROR_EOF) break;
        if (ret < 0) {
            le_yuv_list_free(out);
            set_av_err(err_buf, err_cap, "avcodec_receive_frame failed", ret);
            return -1;
        }
        const AVFrame *src = dec->frame;
        if (dec->hw_pix_fmt != AV_PIX_FMT_NONE && dec->frame->format == dec->hw_pix_fmt) {
            av_frame_unref(dec->sw_frame);
            ret = av_hwframe_transfer_data(dec->sw_frame, dec->frame, 0);
            if (ret < 0) {
                le_yuv_list_free(out);
                set_av_err(err_buf, err_cap, "av_hwframe_transfer_data failed", ret);
                return -1;
            }
            dec->sw_frame->pts = dec->frame->pts;
            dec->sw_frame->colorspace = dec->frame->colorspace;
            dec->sw_frame->color_range = dec->frame->color_range;
            src = dec->sw_frame;
        }

        if (out->count == cap) {
            size_t next_cap = cap ? cap * 2 : 2;
            LeYuvFrameOut *next = (LeYuvFrameOut *)realloc(out->items, next_cap * sizeof(LeYuvFrameOut));
            if (!next) {
                le_yuv_list_free(out);
                set_err(err_buf, err_cap, "out of memory");
                return -1;
            }
            out->items = next;
            cap = next_cap;
        }
        if (copy_frame_to_yuv_out(dec, src, pts_us, &out->items[out->count]) < 0) {
            le_yuv_list_free(out);
            set_err(err_buf, err_cap, "failed to convert decoded frame");
            return -1;
        }
        out->count++;
    }
    return 0;
}

void le_yuv_frame_free(LeYuvFrameOut *f) {
    if (!f) return;
    free(f->y); free(f->u); free(f->v);
    f->y = f->u = f->v = NULL;
    f->y_len = f->u_len = f->v_len = 0;
}

void le_yuv_list_free(LeYuvList *list) {
    if (!list) return;
    for (size_t i = 0; i < list->count; i++) {
        le_yuv_frame_free(&list->items[i]);
    }
    free(list->items);
    list->items = NULL;
    list->count = 0;
}

int le_bgra_to_i420(
    int src_w,
    int src_h,
    int src_stride,
    const uint8_t *src_data,
    int target_height,
    LeYuvFrameOut *out,
    char *err_buf,
    size_t err_cap
) {
    init_av_log_once();
    memset(out, 0, sizeof(*out));
    if (!src_data || src_w <= 0 || src_h <= 0 || src_stride < 0 || src_w > src_stride / 4) {
        set_err(err_buf, err_cap, "invalid BGRA input");
        return -1;
    }
    int dst_w = src_w, dst_h = src_h;
    if (target_height > 0 && src_h > target_height) {
        dst_h = target_height;
        dst_w = (int)((int64_t)src_w * dst_h / src_h);
    }
    dst_w = make_even(dst_w);
    dst_h = make_even(dst_h);
    int cw = dst_w / 2, ch = dst_h / 2;

    struct SwsContext *sws = sws_getContext(
        src_w, src_h, AV_PIX_FMT_BGRA,
        dst_w, dst_h, AV_PIX_FMT_YUV420P,
        SWS_BILINEAR, NULL, NULL, NULL
    );
    if (!sws) {
        set_err(err_buf, err_cap, "sws_getContext failed");
        return -1;
    }
    const int *coeff = sws_getCoefficients(SWS_CS_ITU709);
    sws_setColorspaceDetails(sws, coeff, 1, coeff, 0, 0, 1 << 16, 1 << 16);

    out->is_nv12 = 0;
    out->width = dst_w;
    out->height = dst_h;
    out->y_stride = dst_w;
    out->u_stride = cw;
    out->v_stride = cw;
    out->y_len = (size_t)dst_w * (size_t)dst_h;
    out->u_len = (size_t)cw * (size_t)ch;
    out->v_len = (size_t)cw * (size_t)ch;
    out->matrix = 1; /* bt709 */
    out->full_range = 0;
    out->y = malloc(out->y_len + AV_INPUT_BUFFER_PADDING_SIZE);
    out->u = malloc(out->u_len + AV_INPUT_BUFFER_PADDING_SIZE);
    out->v = malloc(out->v_len + AV_INPUT_BUFFER_PADDING_SIZE);
    if (!out->y || !out->u || !out->v) {
        sws_freeContext(sws);
        le_yuv_frame_free(out);
        set_err(err_buf, err_cap, "out of memory");
        return -1;
    }
    const uint8_t *src_slices[4] = { src_data, NULL, NULL, NULL };
    int src_strides[4] = { src_stride, 0, 0, 0 };
    uint8_t *dst_planes[4] = { out->y, out->u, out->v, NULL };
    int dst_strides[4] = { out->y_stride, out->u_stride, out->v_stride, 0 };
    int rows = sws_scale(sws, src_slices, src_strides, 0, src_h, dst_planes, dst_strides);
    sws_freeContext(sws);
    if (rows != dst_h) {
        le_yuv_frame_free(out);
        set_err(err_buf, err_cap, "BGRA to I420 conversion failed");
        return -1;
    }
    return 0;
}

int le_decode_mjpeg_to_bgra(
    const uint8_t *jpeg,
    size_t jpeg_len,
    uint8_t **out_bgra,
    int *out_w,
    int *out_h
) {
    init_av_log_once();
    *out_bgra = NULL;
    *out_w = 0;
    *out_h = 0;
    if (!jpeg || jpeg_len == 0 || jpeg_len > INT_MAX - AV_INPUT_BUFFER_PADDING_SIZE) return -1;

    const AVCodec *codec = avcodec_find_decoder(AV_CODEC_ID_MJPEG);
    if (!codec) return -1;
    AVCodecContext *ctx = avcodec_alloc_context3(codec);
    if (!ctx) return -1;
    ctx->max_pixels = 8192LL * 4320;
    if (avcodec_open2(ctx, codec, NULL) < 0) { avcodec_free_context(&ctx); return -1; }

    AVPacket *pkt = av_packet_alloc();
    AVFrame *frame = av_frame_alloc();
    int ok = -1;
    if (pkt && frame && av_new_packet(pkt, (int)jpeg_len) >= 0) {
        memcpy(pkt->data, jpeg, jpeg_len);
        if (avcodec_send_packet(ctx, pkt) >= 0 && avcodec_receive_frame(ctx, frame) >= 0) {
            struct SwsContext *sws = sws_getContext(
                frame->width, frame->height, (enum AVPixelFormat)frame->format,
                frame->width, frame->height, AV_PIX_FMT_BGRA,
                SWS_BILINEAR, NULL, NULL, NULL
            );
            if (sws) {
                size_t bytes = (size_t)frame->width * (size_t)frame->height * 4;
                uint8_t *bgra = malloc(bytes + AV_INPUT_BUFFER_PADDING_SIZE);
                if (bgra) {
                    uint8_t *dst_p[4] = { bgra, NULL, NULL, NULL };
                    int dst_s[4] = { frame->width * 4, 0, 0, 0 };
                    if (sws_scale(sws, (const uint8_t *const *)frame->data, frame->linesize, 0, frame->height, dst_p, dst_s) == frame->height) {
                        *out_bgra = bgra;
                        *out_w = frame->width;
                        *out_h = frame->height;
                        ok = 0;
                    } else {
                        free(bgra);
                    }
                }
                sws_freeContext(sws);
            }
        }
    }
    av_frame_free(&frame);
    av_packet_free(&pkt);
    avcodec_free_context(&ctx);
    return ok;
}

#if defined(LIVEENGINE_OS_LINUX)
void *le_yuyv_open(int w, int h, int bt709, int full_range) {
    struct SwsContext *ctx = sws_getContext(w, h, AV_PIX_FMT_YUYV422, w, h, AV_PIX_FMT_BGRA, SWS_BILINEAR, NULL, NULL, NULL);
    const int *coeff = sws_getCoefficients(bt709 ? SWS_CS_ITU709 : SWS_CS_ITU601);
    if (ctx && sws_setColorspaceDetails(ctx, coeff, full_range, coeff, 1, 0, 1<<16, 1<<16) >= 0) return ctx;
    sws_freeContext(ctx);
    return NULL;
}

int le_yuyv_convert(void *ctx, const uint8_t *src, int stride, int w, int h, uint8_t **out) {
    size_t size = (size_t)w * (size_t)h * 4;
    uint8_t *bgra = malloc(size + AV_INPUT_BUFFER_PADDING_SIZE);
    const uint8_t *planes[4] = {src};
    int strides[4] = {stride};
    uint8_t *dst[4] = {bgra};
    int pitches[4] = {w * 4};
    if (bgra && sws_scale(ctx, planes, strides, 0, h, dst, pitches) == h) {
        *out = bgra;
        return 0;
    }
    free(bgra);
    return -1;
}

void le_yuyv_close(void *ctx) {
    sws_freeContext(ctx);
}
#endif
