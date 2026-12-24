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
    void *(*open_mjpeg)(void);
    int (*mjpeg)(void *, const uint8_t *, size_t, uint8_t **, int *, int *);
    void (*close_mjpeg)(void *);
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

enum { LE_CAPTURE_PAUSED = 2, LE_CAPTURE_MINIMIZED = 3 };

/* Returns: 1 = frame available, 0 = timeout, -1 = error, or a pause code above.
 * If *out_owned != 0, the caller must free *out_data via le_capture_free_bytes.
 * Otherwise *out_data points to a capture-owned buffer valid until the next call or close. */
int le_linux_capture_next(
    LeLinuxCapture *cap,
    int timeout_ms,
    uint8_t **out_data,
    int *out_owned,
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
