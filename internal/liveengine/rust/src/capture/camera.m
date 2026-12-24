#import <AVFoundation/AVFoundation.h>
#import <VideoToolbox/VideoToolbox.h>
#include <math.h>
#include <string.h>

typedef struct {
    void *ctx;
    void (*set)(void *, const uint8_t *, size_t);
} LECameraError;

static void failure(LECameraError err, NSString *message) {
    NSData *data = [message dataUsingEncoding:NSUTF8StringEncoding allowLossyConversion:YES];
    err.set(err.ctx, data.bytes, data.length);
}

static NSArray<AVCaptureDevice *> *cameras(void) {
    NSArray *types;
    if (@available(macOS 14.0, *)) {
        types = @[AVCaptureDeviceTypeBuiltInWideAngleCamera, AVCaptureDeviceTypeExternal,
                  AVCaptureDeviceTypeContinuityCamera, AVCaptureDeviceTypeDeskViewCamera];
    } else {
        types = @[AVCaptureDeviceTypeBuiltInWideAngleCamera, AVCaptureDeviceTypeExternalUnknown];
    }
    return [AVCaptureDeviceDiscoverySession discoverySessionWithDeviceTypes:types
        mediaType:AVMediaTypeVideo position:AVCaptureDevicePositionUnspecified].devices;
}

void le_cameras(void *ctx, void (*add)(void *, const char *, const char *), LECameraError err) {
    @autoreleasepool {
        @try {
            for (AVCaptureDevice *device in cameras()) {
                add(ctx, device.uniqueID.UTF8String, device.localizedName.UTF8String);
            }
        } @catch (NSException *exception) {
            failure(err, exception.description);
        }
    }
}

@interface LECamera : NSObject <AVCaptureVideoDataOutputSampleBufferDelegate> {
    AVCaptureSession *_session;
    AVCaptureVideoDataOutput *_output;
    NSCondition *_ready;
    CVPixelBufferRef _latest;
    NSString *_error;
    VTPixelTransferSessionRef _transfer;
    CVPixelBufferPoolRef _pool;
    int _maxHeight;
}
- (NSString *)start:(AVCaptureDevice *)device fps:(int)fps height:(int)height;
- (void)stop;
- (CVPixelBufferRef)next:(int)timeout dimensions:(int *)dims error:(LECameraError)err;
@end

static void resetTransfer(VTPixelTransferSessionRef *session) {
    if (!*session) return;
    VTPixelTransferSessionInvalidate(*session);
    CFRelease(*session);
    *session = NULL;
}

@implementation LECamera
- (void)dealloc {
    CVPixelBufferRelease(_latest);
    CVPixelBufferPoolRelease(_pool);
    resetTransfer(&_transfer);
}

- (void)stop {
    [NSNotificationCenter.defaultCenter removeObserver:self];
    [_output setSampleBufferDelegate:nil queue:NULL];
    [_session stopRunning];
}

- (void)failed:(NSNotification *)notice {
    NSError *error = notice.userInfo[AVCaptureSessionErrorKey];
    [_ready lock];
    _error = error.description ?: notice.name;
    [_ready signal];
    [_ready unlock];
}

- (NSString *)start:(AVCaptureDevice *)device fps:(int)fps height:(int)height {
    NSError *error = nil;
    AVCaptureDeviceInput *input = [AVCaptureDeviceInput deviceInputWithDevice:device error:&error];
    if (!input) return error.description ?: @"cannot create camera input";
    _maxHeight = height;
    _ready = [NSCondition new];
    _session = [AVCaptureSession new];
    _output = [AVCaptureVideoDataOutput new];
    // Choose the smallest format that covers the target, or the largest
    // available for native size. Prefer the closest supported rate at that size.
    AVCaptureDeviceFormat *best = nil;
    CMTime duration = kCMTimeInvalid;
    int bestHeight = 0;
    double bestDistance = INFINITY;
    for (AVCaptureDeviceFormat *format in device.formats) {
        CMVideoDimensions size = CMVideoFormatDescriptionGetDimensions(format.formatDescription);
        if (size.width < 2 || size.height < 2) continue;
        for (AVFrameRateRange *range in format.videoSupportedFrameRateRanges) {
            double rate = MAX(range.minFrameRate, MIN(range.maxFrameRate, fps));
            if (rate <= 0) continue;
            double distance = fabs(rate - fps);
            if (best && size.height == bestHeight && distance >= bestDistance) continue;
            if (best && size.height != bestHeight) {
                if (height > 0 && bestHeight >= height) {
                    if (size.height < height || size.height > bestHeight) continue;
                } else if (size.height < bestHeight) {
                    continue;
                }
            }
            best = format;
            bestHeight = size.height;
            bestDistance = distance;
            duration = CMTimeMaximum(range.minFrameDuration, CMTimeMinimum(range.maxFrameDuration, CMTimeMake(1, fps)));
        }
    }
    if (!best) return @"no usable camera format";
    if (![device lockForConfiguration:&error]) return error.description ?: @"cannot lock camera configuration";
    // macOS can reapply the session preset during commit or startup.
    @try {
        [_session beginConfiguration];
        @try {
            if (![_session canAddInput:input]) return @"cannot attach camera input";
            [_session addInput:input];
            if (![_session canAddOutput:_output]) return @"cannot attach camera output";
            [_session addOutput:_output];
            device.activeFormat = best;
            device.activeVideoMinFrameDuration = duration;
            device.activeVideoMaxFrameDuration = duration;
        } @finally {
            [_session commitConfiguration];
        }

        NSNumber *nv12 = @(kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange);
        NSNumber *pixelFormat = [_output.availableVideoCVPixelFormatTypes containsObject:nv12] ? nv12 : @(kCVPixelFormatType_32BGRA);
        if (![_output.availableVideoCVPixelFormatTypes containsObject:pixelFormat]) return @"camera does not support NV12 or BGRA";
        _output.videoSettings = @{(id)kCVPixelBufferPixelFormatTypeKey:pixelFormat};
        _output.alwaysDiscardsLateVideoFrames = YES;
        [_output setSampleBufferDelegate:self queue:dispatch_queue_create("mygospeak.camera", DISPATCH_QUEUE_SERIAL)];
        NSNotificationCenter *center = NSNotificationCenter.defaultCenter;
        [center addObserver:self selector:@selector(failed:) name:AVCaptureSessionRuntimeErrorNotification object:_session];
        [center addObserver:self selector:@selector(failed:) name:AVCaptureDeviceWasDisconnectedNotification object:device];
        [_session startRunning];
    } @finally {
        [device unlockForConfiguration];
    }
    if (!_session.running) {
        [_ready lock];
        NSString *reason = _error ?: @"camera session did not start";
        [_ready unlock];
        return reason;
    }
    return nil;
}

- (void)captureOutput:(AVCaptureOutput *)output didOutputSampleBuffer:(CMSampleBufferRef)sample
       fromConnection:(AVCaptureConnection *)connection {
    (void)output;
    (void)connection;
    CVPixelBufferRef image = CMSampleBufferGetImageBuffer(sample);
    if (!image) return;
    [_ready lock];
    CVPixelBufferRelease(_latest);
    _latest = CVPixelBufferRetain(image);
    [_ready signal];
    [_ready unlock];
}

- (OSStatus)convert:(CVPixelBufferRef)src into:(CVPixelBufferRef *)dst width:(int)w height:(int)h {
    OSStatus status;
    if (!_transfer) {
        status = VTPixelTransferSessionCreate(NULL, &_transfer);
        if (status) return status;
        status = VTSessionSetProperty(_transfer, kVTPixelTransferPropertyKey_DestinationYCbCrMatrix,
                                      kCVImageBufferYCbCrMatrix_ITU_R_709_2);
        if (status) {
            resetTransfer(&_transfer);
            return status;
        }
    }
    if (_pool) {
        NSDictionary *attrs = (__bridge NSDictionary *)CVPixelBufferPoolGetPixelBufferAttributes(_pool);
        if ([attrs[(id)kCVPixelBufferWidthKey] intValue] != w || [attrs[(id)kCVPixelBufferHeightKey] intValue] != h) {
            CVPixelBufferPoolRelease(_pool);
            _pool = NULL;
        }
    }
    if (!_pool) {
        NSDictionary *attrs = @{(id)kCVPixelBufferWidthKey:@(w), (id)kCVPixelBufferHeightKey:@(h),
            (id)kCVPixelBufferPixelFormatTypeKey:@(kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange),
            (id)kCVPixelBufferIOSurfacePropertiesKey:@{}};
        status = CVPixelBufferPoolCreate(NULL, NULL, (__bridge CFDictionaryRef)attrs, &_pool);
        if (status) return status;
    }
    status = CVPixelBufferPoolCreatePixelBuffer(NULL, _pool, dst);
    return status ?: VTPixelTransferSessionTransferImage(_transfer, src, *dst);
}

- (CVPixelBufferRef)next:(int)timeout dimensions:(int *)dims error:(LECameraError)err {
    [_ready lock];
    if (!_latest && !_error && timeout > 0) {
        [_ready waitUntilDate:[NSDate dateWithTimeIntervalSinceNow:timeout / 1000.0]];
    }
    NSString *reason = _error;
    CVPixelBufferRef image = _latest;
    _latest = NULL;
    [_ready unlock];
    if (reason) {
        failure(err, reason);
        CVPixelBufferRelease(image);
        return NULL;
    }
    if (!image) return NULL;
    int width = (int)CVPixelBufferGetWidth(image), height = (int)CVPixelBufferGetHeight(image);
    dims[0] = width;
    dims[1] = height;
    if (width < 2 || height < 2) {
        failure(err, @"invalid camera frame size");
        CVPixelBufferRelease(image);
        return NULL;
    }
    int h = (_maxHeight > 0 ? MIN(_maxHeight, height) : height) & ~1;
    int w = MAX(2, (int)llround((double)width * h / height / 2) * 2);
    dims[2] = w;
    dims[3] = h;
    if (width == w && height == h &&
        CVPixelBufferGetPixelFormatType(image) == kCVPixelFormatType_420YpCbCr8BiPlanarVideoRange) {
        CFTypeRef matrix = CVBufferGetAttachment(image, kCVImageBufferYCbCrMatrixKey, NULL);
        if (matrix && CFEqual(matrix, kCVImageBufferYCbCrMatrix_ITU_R_709_2)) return image;
    }
    CVPixelBufferRef converted = NULL;
    OSStatus status = [self convert:image into:&converted width:w height:h];
    CVPixelBufferRelease(image);
    if (status) {
        failure(err, [NSString stringWithFormat:@"camera pixel transfer: OSStatus %d", (int)status]);
        CVPixelBufferRelease(converted);
        return NULL;
    }
    return converted;
}
@end

void *le_camera_open(const char *uid, int fps, int height, LECameraError err) {
    @autoreleasepool {
        LECamera *camera = [LECamera new];
        @try {
            NSString *target = [NSString stringWithUTF8String:uid];
            AVCaptureDevice *device = nil;
            for (AVCaptureDevice *candidate in cameras()) {
                if ([candidate.uniqueID isEqualToString:target]) {
                    device = candidate;
                    break;
                }
            }
            NSString *reason = device ? [camera start:device fps:fps height:height] : @"camera disconnected";
            if (!reason) return (__bridge_retained void *)camera;
            failure(err, reason);
        } @catch (NSException *exception) {
            failure(err, exception.description);
        }
        [camera stop];
        return NULL;
    }
}

void le_camera_close(void *ptr) {
    @autoreleasepool {
        LECamera *camera = (__bridge_transfer LECamera *)ptr;
        [camera stop];
    }
}

CVPixelBufferRef le_camera_next(void *ptr, int timeout, int *dims, LECameraError err) {
    @autoreleasepool {
        return [(__bridge LECamera *)ptr next:timeout dimensions:dims error:err];
    }
}

int le_camera_read(CVPixelBufferRef image, uint8_t *dst, size_t len) {
    size_t width = CVPixelBufferGetWidth(image);
    size_t height = CVPixelBufferGetHeight(image);
    if (CVPixelBufferGetPlaneCount(image) != 2 || width == 0 || height > len / width ||
        height / 2 > len / width - height) return kCVReturnInvalidArgument;
    CVReturn status = CVPixelBufferLockBaseAddress(image, kCVPixelBufferLock_ReadOnly);
    if (status) return status;
    for (size_t i = 0; i < 2; i++) {
        const uint8_t *src = CVPixelBufferGetBaseAddressOfPlane(image, i);
        size_t stride = CVPixelBufferGetBytesPerRowOfPlane(image, i);
        if (!src || stride < width || CVPixelBufferGetHeightOfPlane(image, i) != (height >> i)) {
            CVPixelBufferUnlockBaseAddress(image, kCVPixelBufferLock_ReadOnly);
            return kCVReturnInvalidArgument;
        }
        for (size_t row = 0; row < (height >> i); row++) {
            memcpy(dst, src + row * stride, width);
            dst += width;
        }
    }
    return CVPixelBufferUnlockBaseAddress(image, kCVPixelBufferLock_ReadOnly);
}
