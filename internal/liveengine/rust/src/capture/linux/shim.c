#ifdef __linux__

#define _GNU_SOURCE
#include "shim.h"

#include <errno.h>
#include <fcntl.h>
#include <linux/videodev2.h>
#include <poll.h>
#include <pthread.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/ioctl.h>
#include <sys/mman.h>
#include <sys/stat.h>
#include <time.h>
#include <unistd.h>

#include <X11/Xatom.h>
#include <X11/Xlib.h>
#include <X11/Xutil.h>
#include <X11/extensions/Xrandr.h>

#include <pipewire/pipewire.h>
#include <spa/utils/result.h>
#include <spa/param/video/format-utils.h>
#include <spa/param/video/raw.h>

static int64_t now_us(void) {
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (int64_t)ts.tv_sec * 1000000LL + (int64_t)ts.tv_nsec / 1000LL;
}

static void set_cap_err(char *buf, size_t cap, const char *msg) {
    if (buf && cap > 0) snprintf(buf, cap, "%s", msg ? msg : "capture error");
}

static int fail_errno(char *buf, size_t cap) {
    set_cap_err(buf, cap, strerror(errno));
    return -1;
}

enum CaptureBackend {
    CAP_PIPEWIRE = 1,
    CAP_X11_SCREEN = 2,
    CAP_X11_WINDOW = 3,
    CAP_V4L2 = 4,
};

struct V4l2Buf {
    void *start;
    size_t length;
};

struct LeLinuxCapture {
    enum CaptureBackend backend;
    char info[128];
    int fps;

    /* PipeWire state */
    struct pw_thread_loop *pw_loop;
    struct pw_context *pw_ctx;
    struct pw_core *pw_core;
    struct pw_stream *pw_stream;
    struct spa_hook stream_listener;
    struct spa_video_info_raw pw_format;
    int pw_has_format;
    int pw_closed;
    int64_t pw_paused_since_us;
    char pw_error[256];
    pthread_mutex_t pw_mu;
    pthread_cond_t pw_cv;
    /* Double-buffered BGRA slots to eliminate per-frame malloc/free. */
    uint8_t *pw_buf[2];
    size_t pw_cap[2];
    int pw_ready;
    int pw_consumer;
    int pw_w, pw_h, pw_stride;
    int64_t pw_pts_us;
    uint64_t pw_seq;
    uint64_t pw_seen;

    /* X11 state */
    Display *dpy;
    Window xid;
    Atom monitor;

    /* V4L2 state */
    int v4l_fd;
    int v4l_stride;
    LeCameraConverter converter;
    void *v4l_mjpeg;
    void *v4l_converter;
    uint32_t v4l_pixfmt;
    int v4l_w, v4l_h;
    struct V4l2Buf *v4l_bufs;
    unsigned int v4l_nbufs;
};

/* ---------------- PipeWire ---------------- */

static void pw_on_state_changed(void *userdata, enum pw_stream_state old, enum pw_stream_state state, const char *error) {
    LeLinuxCapture *c = (LeLinuxCapture *)userdata;
    pthread_mutex_lock(&c->pw_mu);
    if (state == PW_STREAM_STATE_ERROR || state == PW_STREAM_STATE_UNCONNECTED) {
        if (error && *error) set_cap_err(c->pw_error, sizeof(c->pw_error), error);
        c->pw_closed = 1;
    }
    if (state == PW_STREAM_STATE_STREAMING && old == PW_STREAM_STATE_PAUSED) {
        c->pw_seen = c->pw_seq;
    }
    c->pw_paused_since_us = state == PW_STREAM_STATE_PAUSED ? now_us() : 0;
    pthread_cond_broadcast(&c->pw_cv);
    pthread_mutex_unlock(&c->pw_mu);
}

static void pw_on_param_changed(void *userdata, uint32_t id, const struct spa_pod *param) {
    LeLinuxCapture *c = (LeLinuxCapture *)userdata;
    if (id != SPA_PARAM_Format) return;
    int valid = param && spa_format_video_raw_parse(param, &c->pw_format) >= 0;
    pthread_mutex_lock(&c->pw_mu);
    c->pw_has_format = valid;
    if (valid && c->pw_paused_since_us) c->pw_paused_since_us = now_us();
    pthread_mutex_unlock(&c->pw_mu);
    if (!valid) return;

    uint8_t buf[1024];
    struct spa_pod_builder b = SPA_POD_BUILDER_INIT(buf, sizeof(buf));
    const struct spa_pod *params[2];
    params[0] = spa_pod_builder_add_object(
        &b,
        SPA_TYPE_OBJECT_ParamBuffers, SPA_PARAM_Buffers,
        SPA_PARAM_BUFFERS_dataType, SPA_POD_CHOICE_FLAGS_Int((1 << SPA_DATA_MemPtr) | (1 << SPA_DATA_MemFd)),
        SPA_PARAM_BUFFERS_buffers, SPA_POD_CHOICE_RANGE_Int(4, 2, 8)
    );
    params[1] = spa_pod_builder_add_object(
        &b,
        SPA_TYPE_OBJECT_ParamMeta, SPA_PARAM_Meta,
        SPA_PARAM_META_type, SPA_POD_Id(SPA_META_Header),
        SPA_PARAM_META_size, SPA_POD_Int(sizeof(struct spa_meta_header))
    );
    pw_stream_update_params(c->pw_stream, params, 2);
}

static void pw_on_process(void *userdata) {
    LeLinuxCapture *c = (LeLinuxCapture *)userdata;
    struct pw_buffer *b = pw_stream_dequeue_buffer(c->pw_stream);
    if (!b) return;
    struct pw_buffer *newer;
    while ((newer = pw_stream_dequeue_buffer(c->pw_stream))) {
        pw_stream_queue_buffer(c->pw_stream, b);
        b = newer;
    }

    struct spa_buffer *buf = b->buffer;
    const struct spa_meta_header *header = buf ? spa_buffer_find_meta_data(buf, SPA_META_Header, sizeof(*header)) : NULL;
    if (c->pw_has_format && buf && buf->n_datas > 0 && buf->datas[0].data != NULL &&
        buf->datas[0].chunk && buf->datas[0].chunk->size > 0 &&
        !(buf->datas[0].chunk->flags & (SPA_CHUNK_FLAG_CORRUPTED | SPA_CHUNK_FLAG_EMPTY)) &&
        !(header && (header->flags & (SPA_META_HEADER_FLAG_CORRUPTED | SPA_META_HEADER_FLAG_GAP)))) {
        int w = (int)c->pw_format.size.width;
        int h = (int)c->pw_format.size.height;
        int stride = buf->datas[0].chunk->stride;
        if (w <= 0 || h <= 0 || w > 16384 || h > 16384) {
            pw_stream_queue_buffer(c->pw_stream, b);
            return;
        }
        if (stride == 0) stride = w * 4;
        if (stride >= w * 4) {
            const struct spa_data *plane = &buf->datas[0];
            size_t offset = plane->chunk->offset;
            size_t available = offset <= plane->maxsize ? plane->maxsize - offset : 0;
            if (available > plane->chunk->size) available = plane->chunk->size;
            size_t row_bytes = (size_t)w * 4;
            if (available >= row_bytes && (size_t)(h - 1) <= (available - row_bytes) / (size_t)stride) {
                const uint8_t *src = (const uint8_t *)plane->data + offset;
                int swap_rb = (c->pw_format.format == SPA_VIDEO_FORMAT_RGBA || c->pw_format.format == SPA_VIDEO_FORMAT_RGBx);
                pthread_mutex_lock(&c->pw_mu);
                int slot = (c->pw_consumer == 0) ? 1 : 0;
                size_t needed = row_bytes * (size_t)h;
                if (needed > c->pw_cap[slot] || !c->pw_buf[slot]) {
                    uint8_t *next = (uint8_t *)realloc(c->pw_buf[slot], needed);
                    if (next) {
                        c->pw_buf[slot] = next;
                        c->pw_cap[slot] = needed;
                    }
                }
                if (c->pw_buf[slot] && c->pw_cap[slot] >= needed) {
                    uint8_t *dst = c->pw_buf[slot];
                    if (!swap_rb && (size_t)stride == row_bytes) {
                        memcpy(dst, src, needed);
                    } else {
                        for (int row = 0; row < h; row++) {
                            const uint8_t *srow = src + (size_t)row * (size_t)stride;
                            uint8_t *drow = dst + (size_t)row * row_bytes;
                            if (!swap_rb) {
                                memcpy(drow, srow, row_bytes);
                            } else {
                                for (int x = 0; x < w; x++) {
                                    drow[x * 4 + 0] = srow[x * 4 + 2];
                                    drow[x * 4 + 1] = srow[x * 4 + 1];
                                    drow[x * 4 + 2] = srow[x * 4 + 0];
                                    drow[x * 4 + 3] = 255;
                                }
                            }
                        }
                    }
                    c->pw_ready = slot;
                    c->pw_w = w;
                    c->pw_h = h;
                    c->pw_stride = w * 4;
                    c->pw_pts_us = now_us();
                    c->pw_seq++;
                    pthread_cond_broadcast(&c->pw_cv);
                }
                pthread_mutex_unlock(&c->pw_mu);
            }
        }
    }
    /* Return buffer immediately on PipeWire's process thread to avoid deadlock (#5507). */
    pw_stream_queue_buffer(c->pw_stream, b);
}

static const struct pw_stream_events pw_events = {
    PW_VERSION_STREAM_EVENTS,
    .state_changed = pw_on_state_changed,
    .param_changed = pw_on_param_changed,
    .process = pw_on_process,
};

static int open_pipewire(LeLinuxCapture *c, const char *target, int fd, char *err_buf, size_t err_cap) {
    static int pw_inited = 0;
    if (!pw_inited) {
        pw_init(NULL, NULL);
        pw_inited = 1;
    }
    pthread_mutex_init(&c->pw_mu, NULL);
    pthread_cond_init(&c->pw_cv, NULL);
    c->pw_ready = -1;
    c->pw_consumer = -1;
    uint32_t node_id = (uint32_t)strtoul(target ? target : "0", NULL, 10);
    if (fd < 0 || node_id == 0) {
        set_cap_err(err_buf, err_cap, "invalid PipeWire fd or node id");
        return -1;
    }
    int dup_fd = dup(fd);
    if (dup_fd < 0) return fail_errno(err_buf, err_cap);

    c->pw_loop = pw_thread_loop_new("liveengine-pw", NULL);
    if (!c->pw_loop) {
        close(dup_fd);
        set_cap_err(err_buf, err_cap, "pw_thread_loop_new failed");
        return -1;
    }
    c->pw_ctx = pw_context_new(pw_thread_loop_get_loop(c->pw_loop), NULL, 0);
    if (!c->pw_ctx) {
        close(dup_fd);
        set_cap_err(err_buf, err_cap, "pw_context_new failed");
        return -1;
    }
    int start = pw_thread_loop_start(c->pw_loop);
    if (start < 0) {
        close(dup_fd);
        set_cap_err(err_buf, err_cap, spa_strerror(start));
        return -1;
    }

    pw_thread_loop_lock(c->pw_loop);
    c->pw_core = pw_context_connect_fd(c->pw_ctx, dup_fd, NULL, 0);
    if (!c->pw_core) {
        pw_thread_loop_unlock(c->pw_loop);
        set_cap_err(err_buf, err_cap, "pw_context_connect_fd failed");
        return -1;
    }

    c->pw_stream = pw_stream_new(
        c->pw_core,
        "liveengine-capture",
        pw_properties_new(
            PW_KEY_MEDIA_TYPE, "Video",
            PW_KEY_MEDIA_CATEGORY, "Capture",
            PW_KEY_MEDIA_ROLE, "Screen",
            NULL
        )
    );
    if (!c->pw_stream) {
        pw_thread_loop_unlock(c->pw_loop);
        set_cap_err(err_buf, err_cap, "pw_stream_new failed");
        return -1;
    }

    pw_stream_add_listener(c->pw_stream, &c->stream_listener, &pw_events, c);

    uint8_t buf[1024];
    struct spa_pod_builder b = SPA_POD_BUILDER_INIT(buf, sizeof(buf));
    const struct spa_pod *params[1];
    struct spa_rectangle def_size = SPA_RECTANGLE(1920, 1080);
    struct spa_rectangle min_size = SPA_RECTANGLE(1, 1);
    struct spa_rectangle max_size = SPA_RECTANGLE(8192, 8192);
    struct spa_fraction def_fps = SPA_FRACTION(c->fps > 0 ? c->fps : 30, 1);
    struct spa_fraction min_fps = SPA_FRACTION(0, 1);
    struct spa_fraction max_fps = SPA_FRACTION(60, 1);

    params[0] = spa_pod_builder_add_object(
        &b,
        SPA_TYPE_OBJECT_Format, SPA_PARAM_EnumFormat,
        SPA_FORMAT_mediaType, SPA_POD_Id(SPA_MEDIA_TYPE_video),
        SPA_FORMAT_mediaSubtype, SPA_POD_Id(SPA_MEDIA_SUBTYPE_raw),
        SPA_FORMAT_VIDEO_format, SPA_POD_CHOICE_ENUM_Id(
            5,
            SPA_VIDEO_FORMAT_BGRx,
            SPA_VIDEO_FORMAT_BGRx,
            SPA_VIDEO_FORMAT_BGRA,
            SPA_VIDEO_FORMAT_RGBx,
            SPA_VIDEO_FORMAT_RGBA
        ),
        SPA_FORMAT_VIDEO_size, SPA_POD_CHOICE_RANGE_Rectangle(&def_size, &min_size, &max_size),
        SPA_FORMAT_VIDEO_framerate, SPA_POD_CHOICE_RANGE_Fraction(&def_fps, &min_fps, &max_fps)
    );

    int res = pw_stream_connect(
        c->pw_stream,
        PW_DIRECTION_INPUT,
        node_id,
        PW_STREAM_FLAG_AUTOCONNECT | PW_STREAM_FLAG_MAP_BUFFERS,
        params,
        1
    );
    pw_thread_loop_unlock(c->pw_loop);
    if (res < 0) {
        set_cap_err(err_buf, err_cap, spa_strerror(res));
        return -1;
    }
    snprintf(c->info, sizeof(c->info), "linux-pipewire node=%u", node_id);
    return 0;
}

/* ---------------- X11 ---------------- */

static int x11_error_flag = 0;
static int x11_err_handler(Display *d, XErrorEvent *e) {
    (void)d; (void)e;
    x11_error_flag = 1;
    return 0;
}

static int x11_monitor_rect(LeLinuxCapture *c, int *x, int *y, int *w, int *h) {
    int count = 0;
    XRRMonitorInfo *monitors = XRRGetMonitors(c->dpy, c->xid, True, &count);
    if (!monitors) return 0;
    int found = 0;
    for (int i = 0; i < count; i++) {
        XRRMonitorInfo *m = &monitors[i];
        if (m->name != c->monitor) continue;
        *x = m->x;
        *y = m->y;
        *w = m->width;
        *h = m->height;
        found = *x >= 0 && *y >= 0 && *w > 0 && *h > 0;
        break;
    }
    XRRFreeMonitors(monitors);
    return found;
}

static int open_x11(LeLinuxCapture *c, int is_window, const char *target, char *err_buf, size_t err_cap) {
    c->dpy = XOpenDisplay(NULL);
    if (!c->dpy) {
        set_cap_err(err_buf, err_cap, "XOpenDisplay failed");
        return -1;
    }
    if (is_window) {
        c->xid = (Window)strtoull(target ? target : "0", NULL, 10);
        if (c->xid == 0) {
            set_cap_err(err_buf, err_cap, "invalid X11 window id");
            return -1;
        }
        XErrorHandler prev = XSetErrorHandler(x11_err_handler);
        x11_error_flag = 0;
        XSelectInput(c->dpy, c->xid, StructureNotifyMask);
        XSync(c->dpy, False);
        XSetErrorHandler(prev);
        if (x11_error_flag) {
            set_cap_err(err_buf, err_cap, "X11 window closed or unavailable");
            return -1;
        }
        snprintf(c->info, sizeof(c->info), "linux-x11-window xid=%lu", (unsigned long)c->xid);
    } else {
        c->xid = DefaultRootWindow(c->dpy);
        if (target && *target) {
            char *end;
            c->monitor = strtoul(target, &end, 10);
            XRRSelectInput(c->dpy, c->xid, RRScreenChangeNotifyMask | RRCrtcChangeNotifyMask |
                           RROutputChangeNotifyMask | RRResourceChangeNotifyMask);
            int x, y, w, h;
            if (*end || !c->monitor || c->monitor > UINT32_MAX || !x11_monitor_rect(c, &x, &y, &w, &h)) {
                set_cap_err(err_buf, err_cap, "X11 monitor unavailable");
                return -1;
            }
        }
        snprintf(c->info, sizeof(c->info), "linux-x11-screen monitor=%lu", c->monitor);
    }
    return 0;
}

// Unmapped windows can also be on another workspace. Only claim minimization
// when the window manager supplies both the ICCCM and EWMH hints.
static int x11_pause_reason(LeLinuxCapture *c) {
    Display *d = c->dpy;
    Atom wm = XInternAtom(d, "WM_STATE", True);
    Atom net = XInternAtom(d, "_NET_WM_STATE", True);
    Atom hidden = XInternAtom(d, "_NET_WM_STATE_HIDDEN", True);
    if (!wm || !net || !hidden) return LE_CAPTURE_PAUSED;

    Atom type;
    int format;
    unsigned long count, remaining;
    unsigned char *data = NULL;
    int rc = XGetWindowProperty(d, c->xid, wm, 0, 1, False, wm, &type, &format, &count, &remaining, &data);
    int iconic = rc == Success && type == wm && format == 32 && count && *(long *)data == IconicState;
    XFree(data);
    if (!iconic) return LE_CAPTURE_PAUSED;

    data = NULL;
    rc = XGetWindowProperty(d, c->xid, net, 0, INT32_MAX / 4, False, XA_ATOM, &type, &format, &count, &remaining, &data);
    int reason = LE_CAPTURE_PAUSED;
    if (rc == Success && type == XA_ATOM && format == 32) {
        for (unsigned long i = 0; i < count; ++i) {
            if (((Atom *)data)[i] == hidden) reason = LE_CAPTURE_MINIMIZED;
        }
    }
    XFree(data);
    return reason;
}

// Each synchronous X reply queues earlier events. A destroyed XID can
// already name a different window by the time the next request runs.
static int x11_window_destroyed(LeLinuxCapture *c) {
    XEvent event;
    while (XEventsQueued(c->dpy, QueuedAlready)) {
        XNextEvent(c->dpy, &event);
        if (event.type == DestroyNotify && event.xdestroywindow.window == c->xid) {
            c->xid = None;
            break;
        }
    }
    return c->xid == None;
}

static int capture_x11_frame(
    LeLinuxCapture *c,
    uint8_t **out_data,
    int *out_w,
    int *out_h,
    int *out_stride,
    int64_t *out_pts_us,
    char *err_buf,
    size_t err_cap
) {
    XErrorHandler prev = XSetErrorHandler(x11_err_handler);
    x11_error_flag = 0;

    int x = 0, y = 0, w, h;
    if (c->backend == CAP_X11_WINDOW) {
        XWindowAttributes attr;
        if (!c->xid || !XGetWindowAttributes(c->dpy, c->xid, &attr) || x11_window_destroyed(c) ||
            x11_error_flag || attr.width <= 0 || attr.height <= 0) {
            XSetErrorHandler(prev);
            set_cap_err(err_buf, err_cap, "X11 window closed or unavailable");
            return -1;
        }
        if (attr.map_state != IsViewable) {
            int reason = x11_pause_reason(c);
            XSetErrorHandler(prev);
            return reason;
        }
        w = attr.width; h = attr.height;
    } else if (c->monitor) {
        // This connection subscribes only to RandR. Discard changes that
        // precede the geometry query, not those racing the image read.
        XEvent event;
        while (XEventsQueued(c->dpy, QueuedAfterReading)) XNextEvent(c->dpy, &event);
        if (!c->xid || !x11_monitor_rect(c, &x, &y, &w, &h)) {
            c->xid = None;
            XSetErrorHandler(prev);
            set_cap_err(err_buf, err_cap, "X11 monitor unavailable");
            return -1;
        }
    } else {
        int scr = DefaultScreen(c->dpy);
        w = DisplayWidth(c->dpy, scr);
        h = DisplayHeight(c->dpy, scr);
    }

    XImage *img = XGetImage(c->dpy, c->xid, x, y, (unsigned int)w, (unsigned int)h, AllPlanes, ZPixmap);
    if (c->monitor) {
        // Events catch changes even if the layout was restored. Some servers
        // do not emit events for logical monitor edits, so recheck the rect too.
        int nx, ny, nw, nh;
        if (!x11_monitor_rect(c, &nx, &ny, &nw, &nh)) {
            c->xid = None;
            XSetErrorHandler(prev);
            if (img) XDestroyImage(img);
            set_cap_err(err_buf, err_cap, "X11 monitor unavailable");
            return -1;
        }
        if (XEventsQueued(c->dpy, QueuedAlready) || nx != x || ny != y || nw != w || nh != h) {
            XSetErrorHandler(prev);
            if (img) XDestroyImage(img);
            return 0;
        }
    }
    if (c->backend == CAP_X11_WINDOW && x11_window_destroyed(c)) {
        XSetErrorHandler(prev);
        if (img) XDestroyImage(img);
        set_cap_err(err_buf, err_cap, "X11 window closed or unavailable");
        return -1;
    }
    // Unmapping can race the attributes query above.
    if (!img && c->backend == CAP_X11_WINDOW) {
        XWindowAttributes attr;
        if (XGetWindowAttributes(c->dpy, c->xid, &attr) && attr.map_state != IsViewable) {
            XSetErrorHandler(prev);
            return 0;
        }
    }
    XSetErrorHandler(prev);
    if (!img || x11_error_flag) {
        if (img) XDestroyImage(img);
        set_cap_err(err_buf, err_cap, "XGetImage failed");
        return -1;
    }

    size_t stride = (size_t)w * 4;
    uint8_t *bgra;
    if (img->bits_per_pixel == 32 && img->blue_mask == 0xff && img->green_mask == 0xff00 &&
        img->red_mask == 0xff0000 && img->byte_order == LSBFirst) {
        // The converter ignores alpha. Transfer the XGetImage allocation to the caller.
        bgra = (uint8_t *)img->data;
        stride = img->bytes_per_line;
        img->data = NULL;
    } else {
        bgra = malloc(stride * h);
        if (!bgra) {
            XDestroyImage(img);
            set_cap_err(err_buf, err_cap, "out of memory");
            return -1;
        }
        for (int row = 0; row < h; row++) {
            uint8_t *drow = bgra + (size_t)row * stride;
            for (int col = 0; col < w; col++) {
                unsigned long p = XGetPixel(img, col, row);
                drow[col * 4 + 0] = (uint8_t)(p & 0xff);
                drow[col * 4 + 1] = (uint8_t)((p >> 8) & 0xff);
                drow[col * 4 + 2] = (uint8_t)((p >> 16) & 0xff);
                drow[col * 4 + 3] = 255;
            }
        }
    }
    XDestroyImage(img);
    *out_data = bgra;
    *out_w = w;
    *out_h = h;
    *out_stride = (int)stride;
    *out_pts_us = now_us();
    return 1;
}

static int open_v4l2(LeLinuxCapture *c, const char *target, char *err_buf, size_t err_cap) {
    uintmax_t dev, ino, rdev;
    int offset = 0;
    if (!target || sscanf(target, "%ju:%ju:%ju:%n", &dev, &ino, &rdev, &offset) != 3 || !offset || !target[offset]) {
        set_cap_err(err_buf, err_cap, "invalid V4L2 target");
        return -1;
    }
    int fd = open(target + offset, O_RDWR | O_NONBLOCK | O_CLOEXEC);
    if (fd < 0) return fail_errno(err_buf, err_cap);
    struct stat st;
    if (fstat(fd, &st) < 0) {
        fail_errno(err_buf, err_cap);
        close(fd);
        return -1;
    }
    if (!S_ISCHR(st.st_mode) || st.st_dev != dev || st.st_ino != ino || st.st_rdev != rdev) {
        close(fd);
        set_cap_err(err_buf, err_cap, "V4L2 device changed");
        return -1;
    }
    c->v4l_fd = fd;
    struct v4l2_format fmt;
    memset(&fmt, 0, sizeof(fmt));
    fmt.type = V4L2_BUF_TYPE_VIDEO_CAPTURE;
    fmt.fmt.pix.width = 1280;
    fmt.fmt.pix.height = 720;
    fmt.fmt.pix.pixelformat = V4L2_PIX_FMT_MJPEG;
    fmt.fmt.pix.field = V4L2_FIELD_ANY;
    if (ioctl(c->v4l_fd, VIDIOC_S_FMT, &fmt) < 0 ||
        (fmt.fmt.pix.pixelformat != V4L2_PIX_FMT_MJPEG && fmt.fmt.pix.pixelformat != V4L2_PIX_FMT_YUYV)) {
        fmt.fmt.pix.pixelformat = V4L2_PIX_FMT_YUYV;
        if (ioctl(c->v4l_fd, VIDIOC_S_FMT, &fmt) < 0) return fail_errno(err_buf, err_cap);
    }
    if (fmt.fmt.pix.pixelformat != V4L2_PIX_FMT_MJPEG && fmt.fmt.pix.pixelformat != V4L2_PIX_FMT_YUYV) {
        set_cap_err(err_buf, err_cap, "unsupported camera format");
        return -1;
    }
    if (!fmt.fmt.pix.width || !fmt.fmt.pix.height || fmt.fmt.pix.width > 16384 || fmt.fmt.pix.height > 16384 || fmt.fmt.pix.bytesperline > INT32_MAX) {
        set_cap_err(err_buf, err_cap, "invalid V4L2 dimensions");
        return -1;
    }
    c->v4l_stride = (int)fmt.fmt.pix.bytesperline;
    c->v4l_pixfmt = fmt.fmt.pix.pixelformat;
    c->v4l_w = (int)fmt.fmt.pix.width;
    c->v4l_h = (int)fmt.fmt.pix.height;

    if (c->v4l_pixfmt == V4L2_PIX_FMT_MJPEG) {
        c->v4l_mjpeg = c->converter.open_mjpeg();
        if (!c->v4l_mjpeg) {
            set_cap_err(err_buf, err_cap, "cannot initialize V4L2 MJPEG decoder");
            return -1;
        }
    } else if (c->v4l_pixfmt == V4L2_PIX_FMT_YUYV) {
        unsigned int encoding = fmt.fmt.pix.ycbcr_enc;
        if (!encoding) encoding = V4L2_MAP_YCBCR_ENC_DEFAULT(fmt.fmt.pix.colorspace);
        unsigned int quant = fmt.fmt.pix.quantization;
        if (!quant) quant = V4L2_MAP_QUANTIZATION_DEFAULT(0, fmt.fmt.pix.colorspace, encoding);
        c->v4l_converter = c->converter.open_yuyv(c->v4l_w, c->v4l_h, encoding == V4L2_YCBCR_ENC_709, quant == V4L2_QUANTIZATION_FULL_RANGE);
        if (!c->v4l_converter) {
            set_cap_err(err_buf, err_cap, "cannot convert V4L2 YUYV");
            return -1;
        }
    }
    struct v4l2_requestbuffers req;
    memset(&req, 0, sizeof(req));
    req.count = 4;
    req.type = V4L2_BUF_TYPE_VIDEO_CAPTURE;
    req.memory = V4L2_MEMORY_MMAP;
    if (ioctl(c->v4l_fd, VIDIOC_REQBUFS, &req) < 0) return fail_errno(err_buf, err_cap);
    if (req.count < 2) {
        set_cap_err(err_buf, err_cap, "insufficient V4L2 buffers");
        return -1;
    }
    c->v4l_bufs = (struct V4l2Buf *)calloc(req.count, sizeof(struct V4l2Buf));
    if (!c->v4l_bufs) return fail_errno(err_buf, err_cap);
    c->v4l_nbufs = req.count;
    for (unsigned int i = 0; i < req.count; i++) {
        struct v4l2_buffer buf;
        memset(&buf, 0, sizeof(buf));
        buf.type = V4L2_BUF_TYPE_VIDEO_CAPTURE;
        buf.memory = V4L2_MEMORY_MMAP;
        buf.index = i;
        if (ioctl(c->v4l_fd, VIDIOC_QUERYBUF, &buf) < 0) return fail_errno(err_buf, err_cap);
        c->v4l_bufs[i].length = buf.length;
        c->v4l_bufs[i].start = mmap(NULL, buf.length, PROT_READ | PROT_WRITE, MAP_SHARED, c->v4l_fd, buf.m.offset);
        if (c->v4l_bufs[i].start == MAP_FAILED) return fail_errno(err_buf, err_cap);
        if (ioctl(c->v4l_fd, VIDIOC_QBUF, &buf) < 0) return fail_errno(err_buf, err_cap);
    }
    enum v4l2_buf_type type = V4L2_BUF_TYPE_VIDEO_CAPTURE;
    if (ioctl(c->v4l_fd, VIDIOC_STREAMON, &type) < 0) return fail_errno(err_buf, err_cap);
    snprintf(c->info, sizeof(c->info), "linux-v4l2 %dx%d", c->v4l_w, c->v4l_h);
    return 0;
}

static int decode_v4l2_frame(
    LeLinuxCapture *c, const struct v4l2_buffer *buf,
    uint8_t **out_data, int *out_w, int *out_h, char *err_buf, size_t err_cap
) {
    const struct V4l2Buf *mapped = &c->v4l_bufs[buf->index];
    if (buf->bytesused > mapped->length) {
        set_cap_err(err_buf, err_cap, "V4L2 frame exceeds mapped buffer");
        return -1;
    }
    if (!buf->bytesused || (buf->flags & V4L2_BUF_FLAG_ERROR)) return 0;
    if (c->v4l_pixfmt == V4L2_PIX_FMT_MJPEG) {
        return c->converter.mjpeg(c->v4l_mjpeg, mapped->start, buf->bytesused, out_data, out_w, out_h) == 0;
    }

    uint64_t needed = (uint64_t)c->v4l_stride * (c->v4l_h - 1) + c->v4l_w * 2;
    if ((c->v4l_w & 1) || c->v4l_stride < c->v4l_w * 2 || needed > mapped->length) {
        set_cap_err(err_buf, err_cap, "invalid V4L2 YUYV layout");
        return -1;
    }
    if (buf->bytesused < needed) return 0;
    if (c->converter.yuyv(c->v4l_converter, mapped->start, c->v4l_stride, c->v4l_w, c->v4l_h, out_data) != 0) {
        set_cap_err(err_buf, err_cap, "V4L2 frame decode failed");
        return -1;
    }
    *out_w = c->v4l_w;
    *out_h = c->v4l_h;
    return 1;
}

static int capture_v4l2_frame(
    LeLinuxCapture *c,
    int timeout_ms,
    uint8_t **out_data,
    int *out_w,
    int *out_h,
    int *out_stride,
    int64_t *out_pts_us,
    char *err_buf,
    size_t err_cap
) {
    struct pollfd pfd = { .fd = c->v4l_fd, .events = POLLIN };
    int pr = poll(&pfd, 1, timeout_ms);
    if (pr == 0) return 0;
    if (pr < 0) {
        if (errno == EINTR) return 0;
        return fail_errno(err_buf, err_cap);
    }
    struct v4l2_buffer buf;
    memset(&buf, 0, sizeof(buf));
    buf.type = V4L2_BUF_TYPE_VIDEO_CAPTURE;
    buf.memory = V4L2_MEMORY_MMAP;
    if (ioctl(c->v4l_fd, VIDIOC_DQBUF, &buf) < 0) {
        if (errno == EAGAIN || errno == EINTR) return 0;
        return fail_errno(err_buf, err_cap);
    }
    if (buf.index >= c->v4l_nbufs) {
        set_cap_err(err_buf, err_cap, "invalid V4L2 buffer index");
        return -1;
    }
    int res = decode_v4l2_frame(c, &buf, out_data, out_w, out_h, err_buf, err_cap);
    if (ioctl(c->v4l_fd, VIDIOC_QBUF, &buf) < 0) {
        set_cap_err(err_buf, err_cap, strerror(errno));
        *out_data = NULL;
        return -1;
    }
    if (res == 1) {
        *out_stride = *out_w * 4;
        *out_pts_us = now_us();
    }
    return res;
}

/* ---------------- Public API ---------------- */

LeLinuxCapture *le_linux_capture_open(
    const char *kind,
    const char *target,
    int fd,
    int fps,
    LeCameraConverter converter,
    char *err_buf,
    size_t err_cap
) {
    LeLinuxCapture *c = (LeLinuxCapture *)calloc(1, sizeof(LeLinuxCapture));
    if (!c) {
        set_cap_err(err_buf, err_cap, "out of memory");
        return NULL;
    }
    c->fps = fps > 0 ? fps : 30;
    c->converter = converter;
    c->v4l_fd = -1;

    int rc = -1;
    if (kind && strcmp(kind, "pipewire") == 0) {
        c->backend = CAP_PIPEWIRE;
        rc = open_pipewire(c, target, fd, err_buf, err_cap);
    } else if (kind && strcmp(kind, "x11_screen") == 0) {
        c->backend = CAP_X11_SCREEN;
        rc = open_x11(c, 0, target, err_buf, err_cap);
    } else if (kind && strcmp(kind, "x11_window") == 0) {
        c->backend = CAP_X11_WINDOW;
        rc = open_x11(c, 1, target, err_buf, err_cap);
    } else if (kind && strcmp(kind, "v4l2") == 0) {
        c->backend = CAP_V4L2;
        rc = open_v4l2(c, target, err_buf, err_cap);
    } else {
        set_cap_err(err_buf, err_cap, "unsupported Linux capture kind");
    }
    if (rc < 0) {
        le_linux_capture_close(c);
        return NULL;
    }
    return c;
}

int le_linux_capture_next(
    LeLinuxCapture *c,
    int timeout_ms,
    uint8_t **out_data,
    int *out_owned,
    int *out_w,
    int *out_h,
    int *out_stride,
    int64_t *out_pts_us,
    char *err_buf,
    size_t err_cap
) {
    *out_data = NULL;
    *out_owned = 0;
    *out_w = 0; *out_h = 0; *out_stride = 0; *out_pts_us = 0;
    if (!c) {
        set_cap_err(err_buf, err_cap, "capture closed");
        return -1;
    }

    if (c->backend == CAP_X11_SCREEN || c->backend == CAP_X11_WINDOW) {
        int rc = capture_x11_frame(c, out_data, out_w, out_h, out_stride, out_pts_us, err_buf, err_cap);
        if (rc == 1) *out_owned = 1;
        return rc;
    }
    if (c->backend == CAP_V4L2) {
        return capture_v4l2_frame(c, timeout_ms, out_data, out_w, out_h, out_stride, out_pts_us, err_buf, err_cap);
    }

    struct timespec ts;
    clock_gettime(CLOCK_REALTIME, &ts);
    ts.tv_sec += timeout_ms / 1000;
    ts.tv_nsec += (long)(timeout_ms % 1000) * 1000000L;
    if (ts.tv_nsec >= 1000000000L) {
        ts.tv_sec += 1;
        ts.tv_nsec -= 1000000000L;
    }

    pthread_mutex_lock(&c->pw_mu);
    while (c->pw_seq == c->pw_seen && !c->pw_closed && !c->pw_paused_since_us) {
        int r = pthread_cond_timedwait(&c->pw_cv, &c->pw_mu, &ts);
        if (r == ETIMEDOUT) break;
    }
    if (c->pw_closed) {
        set_cap_err(err_buf, err_cap, *c->pw_error ? c->pw_error : "PipeWire stream closed");
        pthread_mutex_unlock(&c->pw_mu);
        return -1;
    }
    if (c->pw_paused_since_us) {
        // Buffer renegotiation also passes through PAUSED. Allow two 5 fps
        // pause-frame intervals before replacing the last picture.
        const int64_t grace_us = 400000;
        int paused = (c->pw_has_format || c->pw_seq) && now_us() - c->pw_paused_since_us >= grace_us;
        pthread_mutex_unlock(&c->pw_mu);
        return paused ? LE_CAPTURE_PAUSED : 0;
    }
    if (c->pw_ready < 0 || !c->pw_buf[c->pw_ready] || c->pw_seq == c->pw_seen) {
        pthread_mutex_unlock(&c->pw_mu);
        return 0;
    }
    c->pw_seen = c->pw_seq;
    c->pw_consumer = c->pw_ready;
    *out_data = c->pw_buf[c->pw_consumer];
    *out_owned = 0;
    *out_w = c->pw_w;
    *out_h = c->pw_h;
    *out_stride = c->pw_stride;
    *out_pts_us = c->pw_pts_us;
    pthread_mutex_unlock(&c->pw_mu);
    return 1;
}

const char *le_linux_capture_info(LeLinuxCapture *c) {
    return c ? c->info : "";
}

void le_linux_capture_close(LeLinuxCapture *c) {
    if (!c) return;
    if (c->backend == CAP_PIPEWIRE) {
        if (c->pw_loop) {
            pw_thread_loop_lock(c->pw_loop);
            if (c->pw_stream) {
                pw_stream_destroy(c->pw_stream);
                c->pw_stream = NULL;
            }
            if (c->pw_core) {
                pw_core_disconnect(c->pw_core);
                c->pw_core = NULL;
            }
            pw_thread_loop_unlock(c->pw_loop);
            pw_thread_loop_stop(c->pw_loop);
        }
        if (c->pw_ctx) pw_context_destroy(c->pw_ctx);
        if (c->pw_loop) pw_thread_loop_destroy(c->pw_loop);
        free(c->pw_buf[0]);
        free(c->pw_buf[1]);
        pthread_cond_destroy(&c->pw_cv);
        pthread_mutex_destroy(&c->pw_mu);
    } else if (c->backend == CAP_X11_SCREEN || c->backend == CAP_X11_WINDOW) {
        if (c->dpy) XCloseDisplay(c->dpy);
    } else if (c->backend == CAP_V4L2) {
        if (c->v4l_mjpeg) c->converter.close_mjpeg(c->v4l_mjpeg);
        if (c->v4l_converter) c->converter.close_yuyv(c->v4l_converter);
        if (c->v4l_fd >= 0) {
            enum v4l2_buf_type type = V4L2_BUF_TYPE_VIDEO_CAPTURE;
            ioctl(c->v4l_fd, VIDIOC_STREAMOFF, &type);
            for (unsigned int i = 0; i < c->v4l_nbufs; i++) {
                if (c->v4l_bufs[i].start && c->v4l_bufs[i].start != MAP_FAILED) {
                    munmap(c->v4l_bufs[i].start, c->v4l_bufs[i].length);
                }
            }
            free(c->v4l_bufs);
            close(c->v4l_fd);
        }
    }
    free(c);
}

void le_capture_free_bytes(uint8_t *ptr) {
    free(ptr);
}

#endif
