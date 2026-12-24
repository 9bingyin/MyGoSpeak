#define COBJMACROS
#include <windows.h>
#include <initguid.h>
#include <d3d11_1.h>
#include <dxgi1_2.h>
#include "shim.h"

struct LeShare {
    ID3D11Device *device;
    ID3D11DeviceContext *ctx;
    ID3D11VideoDevice *video;
    ID3D11VideoContext1 *vc;
    ID3D11VideoProcessorEnumerator *enumerator;
    ID3D11VideoProcessor *processor;
    ID3D11VideoProcessorOutputView *output;
    IDXGIKeyedMutex *mutex;
    HANDLE handle;
    uint64_t id;
    ULONGLONG retry_after;
    UINT input_width, input_height;
    int width, height;
    DXGI_COLOR_SPACE_TYPE color;
};

void le_share_close(LeShare *s) {
    if (!s) return;
    if (s->handle) CloseHandle(s->handle);
    if (s->mutex) IDXGIKeyedMutex_Release(s->mutex);
    if (s->output) ID3D11VideoProcessorOutputView_Release(s->output);
    if (s->processor) ID3D11VideoProcessor_Release(s->processor);
    if (s->enumerator) ID3D11VideoProcessorEnumerator_Release(s->enumerator);
    if (s->vc) ID3D11VideoContext1_Release(s->vc);
    if (s->video) ID3D11VideoDevice_Release(s->video);
    ID3D11DeviceContext_Release(s->ctx);
    ID3D11Device_Release(s->device);
    free(s);
}

static DXGI_COLOR_SPACE_TYPE input_color(const LeYuvFrameMeta *f) {
    if (f->matrix == 0)
        return f->full_range ? DXGI_COLOR_SPACE_YCBCR_FULL_G22_LEFT_P601 : DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P601;
    if (f->matrix == 2)
        return f->full_range ? DXGI_COLOR_SPACE_YCBCR_FULL_G22_LEFT_P2020 : DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P2020;
    return f->full_range ? DXGI_COLOR_SPACE_YCBCR_FULL_G22_LEFT_P709 : DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P709;
}

static int create_output(LeShare *s) {
    ID3D11Texture2D *texture = NULL;
    IDXGIResource1 *resource = NULL;
    D3D11_TEXTURE2D_DESC desc = {
        .Width = s->width, .Height = s->height, .MipLevels = 1, .ArraySize = 1,
        .Format = DXGI_FORMAT_B8G8R8A8_UNORM, .SampleDesc = {1, 0},
        .BindFlags = D3D11_BIND_RENDER_TARGET | D3D11_BIND_SHADER_RESOURCE,
        .MiscFlags = D3D11_RESOURCE_MISC_SHARED_NTHANDLE | D3D11_RESOURCE_MISC_SHARED_KEYEDMUTEX,
    };
    D3D11_VIDEO_PROCESSOR_OUTPUT_VIEW_DESC view = {.ViewDimension = D3D11_VPOV_DIMENSION_TEXTURE2D};
    int ok = SUCCEEDED(ID3D11Device_CreateTexture2D(s->device, &desc, NULL, &texture)) &&
        SUCCEEDED(ID3D11VideoDevice_CreateVideoProcessorOutputView(
            s->video, (ID3D11Resource *)texture, s->enumerator, &view, &s->output)) &&
        SUCCEEDED(ID3D11Texture2D_QueryInterface(texture, &IID_IDXGIKeyedMutex, (void **)&s->mutex)) &&
        SUCCEEDED(ID3D11Texture2D_QueryInterface(texture, &IID_IDXGIResource1, (void **)&resource)) &&
        SUCCEEDED(IDXGIResource1_CreateSharedHandle(resource, NULL,
            DXGI_SHARED_RESOURCE_READ | DXGI_SHARED_RESOURCE_WRITE, NULL, &s->handle)) && s->handle;
    if (resource) IDXGIResource1_Release(resource);
    if (texture) ID3D11Texture2D_Release(texture);
    return ok;
}

static LeShare *open_share(ID3D11Device *device, const D3D11_TEXTURE2D_DESC *src, const LeYuvFrameMeta *f) {
    static volatile LONG64 next_id;
    ID3D11VideoProcessorEnumerator1 *formats = NULL;
    LeShare *s = calloc(1, sizeof(*s));
    if (!s) return NULL;
    s->device = device;
    ID3D11Device_AddRef(device);
    ID3D11Device_GetImmediateContext(device, &s->ctx);
    s->width = f->width;
    s->height = f->height;
    s->input_width = src->Width;
    s->input_height = src->Height;
    s->color = input_color(f);

    D3D11_VIDEO_PROCESSOR_CONTENT_DESC content = {
        .InputFrameFormat = D3D11_VIDEO_FRAME_FORMAT_PROGRESSIVE,
        .InputFrameRate = {1, 1}, .OutputFrameRate = {1, 1},
        .InputWidth = src->Width, .InputHeight = src->Height,
        .OutputWidth = f->width, .OutputHeight = f->height,
        .Usage = D3D11_VIDEO_USAGE_PLAYBACK_NORMAL,
    };
    DXGI_COLOR_SPACE_TYPE rgb = DXGI_COLOR_SPACE_RGB_FULL_G22_NONE_P709;
    BOOL supported = FALSE;
    if (FAILED(ID3D11Device_QueryInterface(device, &IID_ID3D11VideoDevice, (void **)&s->video)) ||
        FAILED(ID3D11DeviceContext_QueryInterface(s->ctx, &IID_ID3D11VideoContext1, (void **)&s->vc)) ||
        FAILED(ID3D11VideoDevice_CreateVideoProcessorEnumerator(s->video, &content, &s->enumerator)) ||
        FAILED(ID3D11VideoProcessorEnumerator_QueryInterface(
            s->enumerator, &IID_ID3D11VideoProcessorEnumerator1, (void **)&formats)) ||
        FAILED(ID3D11VideoProcessorEnumerator1_CheckVideoProcessorFormatConversion(
            formats, src->Format, s->color, DXGI_FORMAT_B8G8R8A8_UNORM, rgb, &supported)) || !supported ||
        FAILED(ID3D11VideoDevice_CreateVideoProcessor(s->video, s->enumerator, 0, &s->processor)) ||
        !create_output(s)) {
        if (formats) ID3D11VideoProcessorEnumerator1_Release(formats);
        // Do not rebuild the video processor every frame on unsupported devices.
        s->retry_after = GetTickCount64() + 5000;
        return s;
    }
    ID3D11VideoProcessorEnumerator1_Release(formats);

    // D3D11VA surfaces may include alignment padding outside the visible picture.
    RECT visible = {0, 0, f->width, f->height};
    ID3D11VideoContext1_VideoProcessorSetStreamSourceRect(s->vc, s->processor, 0, TRUE, &visible);
    ID3D11VideoContext1_VideoProcessorSetStreamDestRect(s->vc, s->processor, 0, TRUE, &visible);
    ID3D11VideoContext1_VideoProcessorSetStreamAutoProcessingMode(s->vc, s->processor, 0, FALSE);
    ID3D11VideoContext1_VideoProcessorSetStreamColorSpace1(s->vc, s->processor, 0, s->color);
    ID3D11VideoContext1_VideoProcessorSetOutputColorSpace1(s->vc, s->processor, rgb);
    ID3D11VideoContext1_VideoProcessorSetOutputShaderUsage(s->vc, s->processor, TRUE);
    s->id = (uint64_t)InterlockedIncrement64(&next_id);
    return s;
}

static int blit(LeShare *s, ID3D11Texture2D *texture, UINT slice) {
    D3D11_VIDEO_PROCESSOR_INPUT_VIEW_DESC view = {
        .ViewDimension = D3D11_VPIV_DIMENSION_TEXTURE2D, .Texture2D.ArraySlice = slice,
    };
    D3D11_VIDEO_PROCESSOR_STREAM stream = {.Enable = TRUE};
    if (FAILED(ID3D11VideoDevice_CreateVideoProcessorInputView(
            s->video, (ID3D11Resource *)texture, s->enumerator, &view, &stream.pInputSurface))) {
        s->retry_after = GetTickCount64() + 5000;
        return 0;
    }

    // WAIT_TIMEOUT and WAIT_ABANDONED are not FAILED HRESULTs. Only S_OK owns the key.
    HRESULT hr = IDXGIKeyedMutex_AcquireSync(s->mutex, 0, 0);
    if (hr == S_OK) {
        hr = ID3D11VideoContext1_VideoProcessorBlt(s->vc, s->processor, s->output, 0, 1, &stream);
        ID3D11DeviceContext_Flush(s->ctx);
        if (IDXGIKeyedMutex_ReleaseSync(s->mutex, 0) != S_OK) hr = E_FAIL;
    }
    ID3D11VideoProcessorInputView_Release(stream.pInputSurface);
    if (hr == S_OK) hr = ID3D11Device_GetDeviceRemovedReason(s->device);
    if (hr != S_OK && hr != WAIT_TIMEOUT) s->retry_after = GetTickCount64() + 5000;
    return hr == S_OK;
}

int le_share_nv12(LeShare **cache, void *texture, uintptr_t slice, LeYuvFrameMeta *f) {
    ID3D11Texture2D *src = texture;
    if (!src || f->width <= 0 || f->height <= 0) return 0;
    D3D11_TEXTURE2D_DESC desc;
    ID3D11Texture2D_GetDesc(src, &desc);
    if (desc.Format != DXGI_FORMAT_NV12 || slice >= desc.ArraySize ||
        (UINT)f->width > desc.Width || (UINT)f->height > desc.Height) return 0;

    ID3D11Device *device;
    ID3D11Texture2D_GetDevice(src, &device);
    LeShare *s = *cache;
    if (!s || s->device != device || s->width != f->width || s->height != f->height ||
        s->input_width != desc.Width || s->input_height != desc.Height || s->color != input_color(f) ||
        (s->retry_after && GetTickCount64() >= s->retry_after)) {
        le_share_close(s);
        *cache = s = open_share(device, &desc, f);
    }
    ID3D11Device_Release(device);
    if (!s || s->retry_after || !blit(s, src, (UINT)slice)) return 0;
    f->shared_handle = (uintptr_t)s->handle;
    f->shared_id = s->id;
    f->has_frame = 1;
    return 1;
}
