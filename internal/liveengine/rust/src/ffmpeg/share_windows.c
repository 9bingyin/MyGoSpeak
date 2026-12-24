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

static HRESULT create_output(LeShare *s) {
    ID3D11Texture2D *texture = NULL;
    IDXGIResource1 *resource = NULL;
    D3D11_TEXTURE2D_DESC desc = {
        .Width = s->width, .Height = s->height, .MipLevels = 1, .ArraySize = 1,
        .Format = DXGI_FORMAT_B8G8R8A8_UNORM, .SampleDesc = {1, 0},
        .BindFlags = D3D11_BIND_RENDER_TARGET | D3D11_BIND_SHADER_RESOURCE,
        .MiscFlags = D3D11_RESOURCE_MISC_SHARED_NTHANDLE | D3D11_RESOURCE_MISC_SHARED_KEYEDMUTEX,
    };
    D3D11_VIDEO_PROCESSOR_OUTPUT_VIEW_DESC view = {.ViewDimension = D3D11_VPOV_DIMENSION_TEXTURE2D};
    HRESULT hr = ID3D11Device_CreateTexture2D(s->device, &desc, NULL, &texture);
    if (SUCCEEDED(hr)) hr = ID3D11VideoDevice_CreateVideoProcessorOutputView(
        s->video, (ID3D11Resource *)texture, s->enumerator, &view, &s->output);
    if (SUCCEEDED(hr)) hr = ID3D11Texture2D_QueryInterface(texture, &IID_IDXGIKeyedMutex, (void **)&s->mutex);
    if (SUCCEEDED(hr)) hr = ID3D11Texture2D_QueryInterface(texture, &IID_IDXGIResource1, (void **)&resource);
    if (SUCCEEDED(hr)) hr = IDXGIResource1_CreateSharedHandle(resource, NULL,
        DXGI_SHARED_RESOURCE_READ | DXGI_SHARED_RESOURCE_WRITE, NULL, &s->handle);
    if (resource) IDXGIResource1_Release(resource);
    if (texture) ID3D11Texture2D_Release(texture);
    return hr;
}

static LeShare *open_share(ID3D11Device *device, const D3D11_TEXTURE2D_DESC *src, LeYuvFrameMeta *f) {
    static volatile LONG64 next_id;
    ID3D11VideoProcessorEnumerator1 *formats = NULL;
    LeShare *s = calloc(1, sizeof(*s));
    if (!s) {
        f->shared_error = E_OUTOFMEMORY;
        return NULL;
    }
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
    HRESULT hr = ID3D11Device_QueryInterface(device, &IID_ID3D11VideoDevice, (void **)&s->video);
    if (SUCCEEDED(hr)) hr = ID3D11DeviceContext_QueryInterface(s->ctx, &IID_ID3D11VideoContext1, (void **)&s->vc);
    if (SUCCEEDED(hr)) hr = ID3D11VideoDevice_CreateVideoProcessorEnumerator(s->video, &content, &s->enumerator);
    if (SUCCEEDED(hr)) hr = ID3D11VideoProcessorEnumerator_QueryInterface(
        s->enumerator, &IID_ID3D11VideoProcessorEnumerator1, (void **)&formats);
    if (SUCCEEDED(hr)) hr = ID3D11VideoProcessorEnumerator1_CheckVideoProcessorFormatConversion(
        formats, src->Format, s->color, DXGI_FORMAT_B8G8R8A8_UNORM, rgb, &supported);
    if (formats) ID3D11VideoProcessorEnumerator1_Release(formats);
    if (SUCCEEDED(hr) && !supported) return s;
    if (SUCCEEDED(hr)) hr = ID3D11VideoDevice_CreateVideoProcessor(s->video, s->enumerator, 0, &s->processor);
    if (SUCCEEDED(hr)) hr = create_output(s);
    if (FAILED(hr)) {
        f->shared_error = hr;
        le_share_close(s);
        return NULL;
    }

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

static HRESULT blit(LeShare *s, ID3D11Texture2D *texture, UINT slice) {
    D3D11_VIDEO_PROCESSOR_INPUT_VIEW_DESC view = {
        .ViewDimension = D3D11_VPIV_DIMENSION_TEXTURE2D, .Texture2D.ArraySlice = slice,
    };
    D3D11_VIDEO_PROCESSOR_STREAM stream = {.Enable = TRUE};
    HRESULT hr = ID3D11VideoDevice_CreateVideoProcessorInputView(
        s->video, (ID3D11Resource *)texture, s->enumerator, &view, &stream.pInputSurface);
    if (FAILED(hr)) return hr;

    // WAIT_TIMEOUT and WAIT_ABANDONED are not FAILED HRESULTs. Only S_OK owns the key.
    hr = IDXGIKeyedMutex_AcquireSync(s->mutex, 0, 0);
    if (hr == S_OK) {
        hr = ID3D11VideoContext1_VideoProcessorBlt(s->vc, s->processor, s->output, 0, 1, &stream);
        ID3D11DeviceContext_Flush(s->ctx);
        HRESULT release = IDXGIKeyedMutex_ReleaseSync(s->mutex, 0);
        if (hr == S_OK) hr = release;
    }
    ID3D11VideoProcessorInputView_Release(stream.pInputSurface);
    if (hr == S_OK) hr = ID3D11Device_GetDeviceRemovedReason(s->device);
    return hr;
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
        s->input_width != desc.Width || s->input_height != desc.Height || s->color != input_color(f)) {
        le_share_close(s);
        *cache = s = open_share(device, &desc, f);
    }
    ID3D11Device_Release(device);
    if (!s || !s->processor) return 0;
    HRESULT hr = blit(s, src, (UINT)slice);
    if (hr != S_OK) {
        if (hr != WAIT_TIMEOUT) f->shared_error = hr;
        return 0;
    }
    f->shared_handle = (uintptr_t)s->handle;
    f->shared_id = s->id;
    f->has_frame = 1;
    return 1;
}
