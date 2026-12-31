#pragma once

#ifndef WIN32_LEAN_AND_MEAN
#define WIN32_LEAN_AND_MEAN
#endif
#ifndef NOMINMAX
#define NOMINMAX
#endif
#define WIN32_NO_STATUS
#include <windows.h>
#undef WIN32_NO_STATUS
#include <ntstatus.h>
#include <wdf.h>
#include <usb.h>
#include <wdfusb.h>
#include <iddcx.h>
#include <d3d11.h>
#include <dxgi1_2.h>
#include <wincodec.h>
#include <objbase.h>
#include <wrl/client.h>

#include <atomic>
#include <cstdint>
#include <mutex>
#include <new>
#include <vector>

#include "protocol.h"

namespace PineaUsbIdd {

struct MonitorModeSpec {
    uint32_t width;
    uint32_t height;
    uint32_t refreshHz;
};

constexpr MonitorModeSpec kStandardModes[] = {
    {1920u, 1080u, 60u},
    {1920u, 1080u, 30u},
    {1600u, 900u, 60u},
    {1280u, 720u, 60u},
    {1280u, 720u, 30u},
};

struct DeviceContext {
    WDFDEVICE wdfDevice = nullptr;
    WDFUSBDEVICE usbDevice = nullptr;
    WDFUSBINTERFACE usbInterface = nullptr;
    WDFUSBPIPE bulkOutPipe = nullptr;
    WDFWAITLOCK usbLock = nullptr;

    IDDCX_ADAPTER iddAdapter = nullptr;
    IDDCX_MONITOR iddMonitor = nullptr;

    PnibDescriptor remoteDescriptor{};
    std::atomic<uint32_t> connectionEpoch{1};
    std::atomic<bool> usbReady{false};
    std::atomic<bool> monitorArrived{false};
    std::atomic<bool> remoteNeedsBaseline{false};

    HANDLE controlStopEvent = nullptr;
    HANDLE controlThread = nullptr;

    mutable std::mutex configMutex;
    uint32_t desiredWidth = 1920u;
    uint32_t desiredHeight = 1080u;
    uint32_t desiredRefreshHz = 60u;
    uint32_t streamMaxWidth = 1280u;
    uint32_t streamMaxHeight = 720u;
    uint32_t maxRefreshHz = 60u;
    uint8_t desiredTopology = PNIB_TOPOLOGY_UNCHANGED;
    uint8_t lastConfigSeq = 0;
    uint8_t lastStatusTopology = PNIB_TOPOLOGY_UNCHANGED;
    uint32_t lastTopologyEpoch = 0;
    uint8_t lastTopologyConfigSeq = 0;
    uint8_t lastWrittenTopology = PNIB_TOPOLOGY_UNCHANGED;
};

struct AdapterContext {
    DeviceContext* deviceCtx = nullptr;
};

struct MonitorContext {
    DeviceContext* deviceCtx = nullptr;
    IDDCX_MONITOR iddMonitor = nullptr;
    LUID renderAdapterLuid{};

    IDDCX_SWAPCHAIN swapChain = nullptr;
    HANDLE newFrameEvent = nullptr;
    HANDLE stopEvent = nullptr;
    HANDLE workerThread = nullptr;
    HANDLE pendingFrameEvent = nullptr;
    HANDLE usbSendThread = nullptr;

    uint32_t activeWidth = 1920;
    uint32_t activeHeight = 1080;
    uint32_t activeRefreshHz = 60;
    uint32_t outWidth = 0;
    uint32_t outHeight = 0;
    uint32_t lastWireWidth = 0;
    uint32_t lastWireHeight = 0;
    uint16_t lastWireFlags = 0;
    uint32_t frameSeq = 0;
    std::atomic<bool> baselineSent{false};
    bool hasValidFrame = false;

    Microsoft::WRL::ComPtr<ID3D11Device> d3dDevice;
    Microsoft::WRL::ComPtr<ID3D11DeviceContext> d3dContext;
    Microsoft::WRL::ComPtr<ID3D11Texture2D> stagingTex;
    uint32_t stagingWidth = 0;
    uint32_t stagingHeight = 0;

    Microsoft::WRL::ComPtr<ID3D11VideoDevice> videoDevice;
    Microsoft::WRL::ComPtr<ID3D11VideoContext> videoContext;
    Microsoft::WRL::ComPtr<ID3D11VideoProcessorEnumerator> vpEnum;
    Microsoft::WRL::ComPtr<ID3D11VideoProcessor> videoProc;
    Microsoft::WRL::ComPtr<ID3D11Texture2D> gpuSrcTex;
    Microsoft::WRL::ComPtr<ID3D11Texture2D> gpuScaledTex;
    uint32_t vpSrcWidth = 0;
    uint32_t vpSrcHeight = 0;
    uint32_t vpDstWidth = 0;
    uint32_t vpDstHeight = 0;
    bool gpuScalerFailed = false;

    struct DownscaleSample {
        uint32_t i0;
        uint32_t i1;
        uint32_t w;
    };
    uint32_t lutSrcWidth = 0;
    uint32_t lutSrcHeight = 0;
    uint32_t lutDstWidth = 0;
    uint32_t lutDstHeight = 0;
    std::vector<DownscaleSample> lutX;
    std::vector<DownscaleSample> lutY;

    std::mutex pendingMutex;
    std::vector<uint8_t> pendingBgra;
    uint32_t pendingWidth = 0;
    uint32_t pendingHeight = 0;
    uint32_t pendingSrcWidth = 0;
    uint32_t pendingSrcHeight = 0;
    uint32_t pendingRefreshHz = 60;
    bool pendingReady = false;

    std::vector<uint8_t> transferBuf;
    std::vector<uint8_t> jpegEncodeBuf;
    std::vector<uint8_t> downscaledBgra;
    std::vector<uint8_t> prevBgraFrame;
};

} // namespace PineaUsbIdd

using PineaDeviceContext = PineaUsbIdd::DeviceContext;
using PineaAdapterContext = PineaUsbIdd::AdapterContext;
using PineaMonitorContext = PineaUsbIdd::MonitorContext;

WDF_DECLARE_CONTEXT_TYPE_WITH_NAME(PineaDeviceContext, PineaGetDeviceContext)
WDF_DECLARE_CONTEXT_TYPE_WITH_NAME(PineaAdapterContext, PineaGetAdapterContext)
WDF_DECLARE_CONTEXT_TYPE_WITH_NAME(PineaMonitorContext, PineaGetMonitorContext)

extern "C" {

DRIVER_INITIALIZE DriverEntry;
EVT_WDF_DRIVER_DEVICE_ADD PineaEvtDeviceAdd;

EVT_WDF_DEVICE_PREPARE_HARDWARE PineaEvtDevicePrepareHardware;
EVT_WDF_DEVICE_RELEASE_HARDWARE PineaEvtDeviceReleaseHardware;
EVT_WDF_DEVICE_D0_ENTRY PineaEvtDeviceD0Entry;
EVT_WDF_DEVICE_D0_EXIT PineaEvtDeviceD0Exit;
EVT_WDF_OBJECT_CONTEXT_CLEANUP PineaEvtDeviceCleanup;
EVT_WDF_OBJECT_CONTEXT_CLEANUP PineaEvtMonitorCleanup;

EVT_IDD_CX_ADAPTER_INIT_FINISHED PineaEvtAdapterInitFinished;
EVT_IDD_CX_ADAPTER_COMMIT_MODES PineaEvtAdapterCommitModes;
EVT_IDD_CX_PARSE_MONITOR_DESCRIPTION PineaEvtParseMonitorDescription;
EVT_IDD_CX_MONITOR_GET_DEFAULT_DESCRIPTION_MODES PineaEvtMonitorGetDefaultDescriptionModes;
EVT_IDD_CX_MONITOR_QUERY_TARGET_MODES PineaEvtMonitorQueryTargetModes;
EVT_IDD_CX_MONITOR_ASSIGN_SWAPCHAIN PineaEvtMonitorAssignSwapChain;
EVT_IDD_CX_MONITOR_UNASSIGN_SWAPCHAIN PineaEvtMonitorUnassignSwapChain;

} // extern "C"
