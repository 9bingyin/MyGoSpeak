#ifndef LIVEENGINE_LINUX_CAPTURE_H
#define LIVEENGINE_LINUX_CAPTURE_H

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

typedef struct LeLinuxCapture LeLinuxCapture;

/* kind: "pipewire", "x11_screen", "x11_window", "v4l2" */
typedef struct LeCameraConverter {
    int (*mjpeg)(const uint8_t *, size_t, uint8_t **, int *, int *);
    void *(*open_yuyv)(int, int, int, int);
    int (*yuyv)(void *, const uint8_t *, int, int, int, uint8_t **);
    void (*close_yuyv)(void *);
} LeCameraConverter;

LeLinuxCapture *le_linux_capture_open(
    const char *kind,
    const char *target,
    int fd,
    int fps,
    LeCameraConverter converter,
    char *err_buf,
    size_t err_cap
);

/* Returns: 1 = frame copied, 0 = timeout, -1 = error */
int le_linux_capture_next(
    LeLinuxCapture *cap,
    int timeout_ms,
    uint8_t **out_data,
    int *out_w,
    int *out_h,
    int *out_stride,
    int64_t *out_pts_us,
    char *err_buf,
    size_t err_cap
);

const char *le_linux_capture_info(LeLinuxCapture *cap);
void le_linux_capture_close(LeLinuxCapture *cap);
void le_capture_free_bytes(uint8_t *ptr);

#ifdef __cplusplus
}
#endif

#endif
