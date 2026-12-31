#include "Driver.h"

#include <algorithm>
#include <cstdarg>
#include <cstdio>
#include <cstring>

using Microsoft::WRL::ComPtr;

namespace PineaUsbIdd {

namespace {

void LogTrace(const char* fmt, ...) {
    char msg[512];
    va_list args;
    va_start(args, fmt);
    const int n = std::vsnprintf(msg, sizeof(msg) - 2, fmt, args);
    va_end(args);
    if (n <= 0) {
        return;
    }
    const size_t len = static_cast<size_t>(std::min<int>(n, static_cast<int>(sizeof(msg) - 2)));
    msg[len] = '\n';
    msg[len + 1] = '\0';
    OutputDebugStringA(msg);

    const char* paths[2] = {
        "C:\\ProgramData\\PineaUsbIdd.log",
        "C:\\Windows\\Temp\\PineaUsbIdd.log",
    };
    for (const char* path : paths) {
        HANDLE h = CreateFileA(
            path,
            FILE_APPEND_DATA,
            FILE_SHARE_READ | FILE_SHARE_WRITE,
            nullptr,
            OPEN_ALWAYS,
            FILE_ATTRIBUTE_NORMAL,
            nullptr
        );
        if (h != INVALID_HANDLE_VALUE) {
            DWORD written = 0;
            WriteFile(h, msg, static_cast<DWORD>(len + 1), &written, nullptr);
            CloseHandle(h);
            break;
        }
    }
}

// Valid 128-byte VESA EDID 1.3 block: 1920x1080@60Hz preferred native timing
// + 1280x720@60Hz secondary timing, checksum valid at byte 127 (sum % 256 == 0).
constexpr uint8_t kDefaultEdid[128] = {
    0x00, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0x00,
    0x41, 0xC1, 0x01, 0x00, 0x01, 0x00, 0x00, 0x00,
    0x01, 0x24, 0x01, 0x03, 0x80, 0x35, 0x1E, 0x78,
    0x0A, 0xEE, 0x91, 0xA3, 0x54, 0x4C, 0x99, 0x26,
    0x0F, 0x50, 0x54, 0x21, 0x08, 0x00, 0x01, 0x01,
    0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01, 0x01,
    0x01, 0x01, 0x01, 0x01, 0x01, 0x01,
    // Descriptor 1 (preferred): 1920x1080 @ 60Hz (148.50 MHz, 2200x1125 total)
    0x02, 0x3A, 0x80, 0x18, 0x71, 0x38, 0x2D, 0x40,
    0x58, 0x2C, 0x45, 0x00, 0x0F, 0x28, 0x21, 0x00, 0x00, 0x1E,
    // Descriptor 2 (secondary): 1280x720 @ 60Hz (74.25 MHz, 1650x750 total)
    0x01, 0x1D, 0x00, 0x72, 0x51, 0xD0, 0x1E, 0x20,
    0x6E, 0x28, 0x55, 0x00, 0x0F, 0x28, 0x21, 0x00, 0x00, 0x1E,
    // Descriptor 3: Monitor Name "PineaCAM USB"
    0x00, 0x00, 0x00, 0xFC, 0x00, 0x50, 0x69, 0x6E,
    0x65, 0x61, 0x43, 0x41, 0x4D, 0x20, 0x55, 0x53, 0x42, 0x0A,
    // Descriptor 4: Display Range Limits
    0x00, 0x00, 0x00, 0xFD, 0x00, 0x18, 0x4B, 0x0F,
    0x55, 0x10, 0x00, 0x0A, 0x0A, 0x0A, 0x0A, 0x0A, 0x0A, 0x0A,
    0x00, 0x00 // byte 127 computed/fixed below in BuildEdidCopy
};

void EncodeDtd(uint8_t dtd[18], uint32_t w, uint32_t h, uint32_t hz) {
    const uint32_t hBlank = (w == 1920u) ? 280u : ((w == 1280u) ? 370u : 160u);
    const uint32_t vBlank = (h == 1080u) ? 45u : 30u;
    const uint32_t hSyncOff = (w >= 1920u) ? 88u : 48u;
    const uint32_t hSyncW = 44u;
    const uint32_t vSyncOff = 4u;
    const uint32_t vSyncW = 5u;

    const uint64_t totalPx = static_cast<uint64_t>(w + hBlank) * (h + vBlank);
    uint32_t pclk10k = static_cast<uint32_t>((totalPx * hz + 5000ull) / 10000ull);
    pclk10k = std::clamp<uint32_t>(pclk10k, 1u, 65535u);

    dtd[0] = static_cast<uint8_t>(pclk10k & 0xFFu);
    dtd[1] = static_cast<uint8_t>((pclk10k >> 8) & 0xFFu);
    dtd[2] = static_cast<uint8_t>(w & 0xFFu);
    dtd[3] = static_cast<uint8_t>(hBlank & 0xFFu);
    dtd[4] = static_cast<uint8_t>((((w >> 8) & 0x0Fu) << 4) | ((hBlank >> 8) & 0x0Fu));
    dtd[5] = static_cast<uint8_t>(h & 0xFFu);
    dtd[6] = static_cast<uint8_t>(vBlank & 0xFFu);
    dtd[7] = static_cast<uint8_t>((((h >> 8) & 0x0Fu) << 4) | ((vBlank >> 8) & 0x0Fu));
    dtd[8] = static_cast<uint8_t>(hSyncOff & 0xFFu);
    dtd[9] = static_cast<uint8_t>(hSyncW & 0xFFu);
    dtd[10] = static_cast<uint8_t>(((vSyncOff & 0x0Fu) << 4) | (vSyncW & 0x0Fu));
    dtd[11] = static_cast<uint8_t>(
        (((hSyncOff >> 8) & 0x03u) << 6) |
        (((hSyncW >> 8) & 0x03u) << 4) |
        (((vSyncOff >> 4) & 0x03u) << 2) |
        ((vSyncW >> 4) & 0x03u)
    );
    dtd[12] = 0x0Fu;
    dtd[13] = 0x28u;
    dtd[14] = 0x21u;
    dtd[15] = 0x00u;
    dtd[16] = 0x00u;
    dtd[17] = 0x1Eu;
}

void BuildEdidCopy(uint8_t outEdid[128], uint32_t prefW, uint32_t prefH, uint32_t prefHz) {
    std::memcpy(outEdid, kDefaultEdid, 128);
    EncodeDtd(outEdid + 54, prefW, prefH, prefHz);
    if (prefW == 1280u && prefH == 720u && prefHz == 60u) {
        EncodeDtd(outEdid + 72, 1920u, 1080u, 60u);
    } else {
        EncodeDtd(outEdid + 72, 1280u, 720u, 60u);
    }
    uint8_t sum = 0;
    for (size_t i = 0; i < 127; ++i) {
        sum = static_cast<uint8_t>(sum + outEdid[i]);
    }
    outEdid[127] = static_cast<uint8_t>((256u - sum) & 0xFFu);
}

std::vector<MonitorModeSpec> BuildPrioritizedModes(const DeviceContext* devCtx) {
    uint32_t prefW = 1920u;
    uint32_t prefH = 1080u;
    uint32_t prefHz = 60u;
    if (devCtx) {
        std::lock_guard<std::mutex> lk(devCtx->configMutex);
        prefW = devCtx->desiredWidth;
        prefH = devCtx->desiredHeight;
        prefHz = devCtx->desiredRefreshHz;
    }

    std::vector<MonitorModeSpec> modes;
    modes.reserve(ARRAYSIZE(kStandardModes) + 1u);
    modes.push_back(MonitorModeSpec{prefW, prefH, prefHz});
    for (const auto& stdMode : kStandardModes) {
        if (stdMode.width == prefW && stdMode.height == prefH && stdMode.refreshHz == prefHz) {
            continue;
        }
        modes.push_back(stdMode);
    }
    return modes;
}

std::vector<MonitorModeSpec> ParseEdidModes(const uint8_t* edid, UINT edidSize) {
    std::vector<MonitorModeSpec> modes;
    modes.reserve(ARRAYSIZE(kStandardModes) + 1u);
    if (edid && edidSize >= 72u) {
        const uint8_t* dtd = edid + 54;
        const uint32_t pclk10k = static_cast<uint32_t>(dtd[0]) | (static_cast<uint32_t>(dtd[1]) << 8);
        if (pclk10k > 0u) {
            const uint32_t w = static_cast<uint32_t>(dtd[2]) | ((static_cast<uint32_t>(dtd[4] >> 4) & 0x0Fu) << 8);
            const uint32_t hb = static_cast<uint32_t>(dtd[3]) | (static_cast<uint32_t>(dtd[4] & 0x0Fu) << 8);
            const uint32_t h = static_cast<uint32_t>(dtd[5]) | ((static_cast<uint32_t>(dtd[7] >> 4) & 0x0Fu) << 8);
            const uint32_t vb = static_cast<uint32_t>(dtd[6]) | (static_cast<uint32_t>(dtd[7] & 0x0Fu) << 8);
            const uint64_t totalPx = static_cast<uint64_t>(w + hb) * (h + vb);
            const uint32_t hz = (totalPx > 0u)
                ? static_cast<uint32_t>((static_cast<uint64_t>(pclk10k) * 10000ull + totalPx / 2ull) / totalPx)
                : 60u;
            if (w >= 640u && w <= 3840u && h >= 480u && h <= 2160u && hz >= 10u && hz <= 120u) {
                modes.push_back(MonitorModeSpec{w, h, hz});
            }
        }
    }
    for (const auto& stdMode : kStandardModes) {
        bool dup = false;
        for (const auto& m : modes) {
            if (m.width == stdMode.width && m.height == stdMode.height && m.refreshHz == stdMode.refreshHz) {
                dup = true;
                break;
            }
        }
        if (!dup) {
            modes.push_back(stdMode);
        }
    }
    return modes;
}

constexpr UINT32 kVideoStandardVesaDmt = 1u; /* D3DKMDT_VSS_VESA_DMT */

void FillSignalInfo(DISPLAYCONFIG_VIDEO_SIGNAL_INFO& info, uint32_t w, uint32_t h, uint32_t hz, bool isTargetMode) {
    RtlZeroMemory(&info, sizeof(info));
    info.videoStandard = kVideoStandardVesaDmt;
    info.totalSize.cx = static_cast<LONG>(w + 160u);
    info.totalSize.cy = static_cast<LONG>(h + 30u);
    info.activeSize.cx = static_cast<LONG>(w);
    info.activeSize.cy = static_cast<LONG>(h);
    info.AdditionalSignalInfo.vSyncFreqDivider = isTargetMode ? 1u : 0u;
    info.AdditionalSignalInfo.videoStandard = kVideoStandardVesaDmt;
    info.vSyncFreq.Numerator = hz;
    info.vSyncFreq.Denominator = 1;
    info.hSyncFreq.Numerator = hz * (h + 30u);
    info.hSyncFreq.Denominator = 1;
    info.pixelRate = static_cast<UINT64>(info.totalSize.cx) * info.totalSize.cy * hz;
    info.scanLineOrdering = DISPLAYCONFIG_SCANLINE_ORDERING_PROGRESSIVE;
}

NTSTATUS SendVendorControl(
    DeviceContext* devCtx,
    WDF_USB_BMREQUEST_DIRECTION direction,
    uint8_t request,
    uint16_t value,
    void* buffer,
    ULONG bufferSize,
    PULONG bytesTransferred = nullptr
) {
    if (!devCtx || !devCtx->usbDevice || !devCtx->usbInterface) {
        return STATUS_DEVICE_NOT_CONNECTED;
    }

    WDF_USB_CONTROL_SETUP_PACKET setup;
    WDF_USB_CONTROL_SETUP_PACKET_INIT_VENDOR(
        &setup,
        direction,
        BmRequestToInterface,
        request,
        value,
        WdfUsbInterfaceGetInterfaceNumber(devCtx->usbInterface)
    );

    WDF_MEMORY_DESCRIPTOR memDesc;
    WDF_MEMORY_DESCRIPTOR* pMemDesc = nullptr;
    if (buffer && bufferSize > 0) {
        WDF_MEMORY_DESCRIPTOR_INIT_BUFFER(&memDesc, buffer, bufferSize);
        pMemDesc = &memDesc;
    }

    WDF_REQUEST_SEND_OPTIONS opts;
    WDF_REQUEST_SEND_OPTIONS_INIT(&opts, WDF_REQUEST_SEND_OPTION_TIMEOUT);
    WDF_REQUEST_SEND_OPTIONS_SET_TIMEOUT(&opts, WDF_REL_TIMEOUT_IN_MS(1000));

    WdfWaitLockAcquire(devCtx->usbLock, nullptr);
    NTSTATUS status = WdfUsbTargetDeviceSendControlTransferSynchronously(
        devCtx->usbDevice,
        nullptr,
        &opts,
        &setup,
        pMemDesc,
        bytesTransferred
    );
    WdfWaitLockRelease(devCtx->usbLock);
    return status;
}

NTSTATUS SendBulkOutPacket(DeviceContext* devCtx, const uint8_t* data, size_t size) {
    if (!devCtx || !devCtx->bulkOutPipe || !devCtx->usbReady.load(std::memory_order_acquire)) {
        return STATUS_DEVICE_NOT_CONNECTED;
    }
    if (!data || size == 0 || size > sizeof(PnibFrameHeader) + PNIB_MAX_PAYLOAD_BYTES) {
        return STATUS_INVALID_PARAMETER;
    }

    WDFREQUEST request = nullptr;
    WDFMEMORY memory = nullptr;
    NTSTATUS status = WdfRequestCreate(WDF_NO_OBJECT_ATTRIBUTES, WdfUsbTargetPipeGetIoTarget(devCtx->bulkOutPipe), &request);
    if (!NT_SUCCESS(status)) {
        return status;
    }

    void* memPtr = nullptr;
    WDF_OBJECT_ATTRIBUTES memAttrs;
    WDF_OBJECT_ATTRIBUTES_INIT(&memAttrs);
    memAttrs.ParentObject = request;
    status = WdfMemoryCreate(&memAttrs, NonPagedPoolNx, 0, size, &memory, &memPtr);
    if (!NT_SUCCESS(status)) {
        WdfObjectDelete(request);
        return status;
    }
    std::memcpy(memPtr, data, size);

    status = WdfUsbTargetPipeFormatRequestForWrite(devCtx->bulkOutPipe, request, memory, nullptr);
    if (!NT_SUCCESS(status)) {
        WdfObjectDelete(request);
        return status;
    }

    WDF_REQUEST_SEND_OPTIONS opts;
    WDF_REQUEST_SEND_OPTIONS_INIT(
        &opts,
        WDF_REQUEST_SEND_OPTION_SYNCHRONOUS | WDF_REQUEST_SEND_OPTION_TIMEOUT
    );
    WDF_REQUEST_SEND_OPTIONS_SET_TIMEOUT(&opts, WDF_REL_TIMEOUT_IN_MS(5000));

    if (!WdfRequestSend(request, WdfUsbTargetPipeGetIoTarget(devCtx->bulkOutPipe), &opts)) {
        status = WdfRequestGetStatus(request);
        if (NT_SUCCESS(status)) {
            status = STATUS_UNSUCCESSFUL;
        }
    } else {
        status = WdfRequestGetStatus(request);
    }

    WdfObjectDelete(request);
    return status;
}

NTSTATUS QueryRemoteStatus(DeviceContext* devCtx, PnibDeviceStatus& outStatus) {
    ULONG transferred = 0;
    RtlZeroMemory(&outStatus, sizeof(outStatus));
    const NTSTATUS st = SendVendorControl(
        devCtx,
        BmRequestDeviceToHost,
        PNIB_REQ_GET_STATUS,
        0,
        &outStatus,
        sizeof(outStatus),
        &transferred
    );
    if (NT_SUCCESS(st) && transferred < sizeof(outStatus)) {
        return STATUS_DATA_ERROR;
    }
    return st;
}

NTSTATUS QueryRemoteConfig(DeviceContext* devCtx, PnibDisplayConfig& outConfig) {
    ULONG transferred = 0;
    RtlZeroMemory(&outConfig, sizeof(outConfig));
    const NTSTATUS st = SendVendorControl(
        devCtx,
        BmRequestDeviceToHost,
        PNIB_REQ_GET_CONFIG,
        0,
        &outConfig,
        sizeof(outConfig),
        &transferred
    );
    if (NT_SUCCESS(st) && transferred < sizeof(outConfig)) {
        return STATUS_DATA_ERROR;
    }
    return st;
}

bool WriteTopologyIpc(
    uint32_t connectionEpoch,
    uint8_t configSeq,
    uint8_t topology,
    uint32_t width,
    uint32_t height,
    uint32_t refreshHz
) {
    const char* topoName = nullptr;
    switch (topology) {
        case PNIB_TOPOLOGY_CLONE:
            topoName = "clone";
            break;
        case PNIB_TOPOLOGY_EXTEND:
            topoName = "extend";
            break;
        case PNIB_TOPOLOGY_INTERNAL:
            topoName = "internal";
            break;
        default:
            return false;
    }

    char payload[128]{};
    const int n = std::snprintf(
        payload,
        sizeof(payload),
        "%u:%u:%s:%u:%u:%u\n",
        connectionEpoch,
        static_cast<unsigned>(configSeq),
        topoName,
        width,
        height,
        refreshHz
    );
    if (n <= 0 || n >= static_cast<int>(sizeof(payload))) {
        return false;
    }

    const wchar_t* tmpPath = L"C:\\ProgramData\\PineaUsbIdd.topology.tmp";
    const wchar_t* dstPath = L"C:\\ProgramData\\PineaUsbIdd.topology";
    HANDLE h = CreateFileW(
        tmpPath,
        GENERIC_WRITE,
        0,
        nullptr,
        CREATE_ALWAYS,
        FILE_ATTRIBUTE_NORMAL,
        nullptr
    );
    if (h == INVALID_HANDLE_VALUE) {
        LogTrace("WriteTopologyIpc: CreateFileW failed err=%lu", GetLastError());
        return false;
    }
    DWORD written = 0;
    const BOOL okWrite = WriteFile(h, payload, static_cast<DWORD>(n), &written, nullptr);
    FlushFileBuffers(h);
    CloseHandle(h);
    if (!okWrite || written != static_cast<DWORD>(n)) {
        DeleteFileW(tmpPath);
        LogTrace("WriteTopologyIpc: WriteFile failed err=%lu", GetLastError());
        return false;
    }
    if (!MoveFileExW(tmpPath, dstPath, MOVEFILE_REPLACE_EXISTING | MOVEFILE_WRITE_THROUGH)) {
        LogTrace("WriteTopologyIpc: MoveFileExW failed err=%lu", GetLastError());
        DeleteFileW(tmpPath);
        return false;
    }
    LogTrace(
        "WriteTopologyIpc: wrote %u:%u:%s:%ux%u@%uHz",
        connectionEpoch,
        static_cast<unsigned>(configSeq),
        topoName,
        width,
        height,
        refreshHz
    );
    return true;
}

void ApplyRemoteDisplayConfig(
    DeviceContext* devCtx,
    const PnibDisplayConfig& cfg,
    bool notifyModes,
    bool writeTopology
) {
    if (!devCtx) {
        return;
    }

    bool modesChanged = false;
    bool streamChanged = false;
    bool shouldWriteTopo = false;
    uint32_t effW = 1920u;
    uint32_t effH = 1080u;
    uint32_t effHz = 60u;
    const uint32_t curEpoch = devCtx->connectionEpoch.load(std::memory_order_acquire);

    {
        std::lock_guard<std::mutex> lk(devCtx->configMutex);

        uint32_t newW = devCtx->desiredWidth;
        uint32_t newH = devCtx->desiredHeight;
        uint32_t newHz = devCtx->desiredRefreshHz;
        if (cfg.desired_width >= 640u && cfg.desired_width <= 3840u &&
            cfg.desired_height >= 480u && cfg.desired_height <= 2160u) {
            newW = cfg.desired_width;
            newH = cfg.desired_height;
        }
        if (cfg.desired_refresh_hz >= 10u && cfg.desired_refresh_hz <= 120u) {
            newHz = cfg.desired_refresh_hz;
        }

        const uint32_t newMaxW = std::clamp<uint32_t>(
            cfg.stream_max_width > 0u ? cfg.stream_max_width : 1280u,
            320u,
            1920u
        );
        const uint32_t newMaxH = std::clamp<uint32_t>(
            cfg.stream_max_height > 0u ? cfg.stream_max_height : 720u,
            240u,
            1080u
        );
        const uint32_t newMaxHz = std::clamp<uint32_t>(
            cfg.max_refresh_hz > 0u ? cfg.max_refresh_hz : 60u,
            10u,
            120u
        );

        if (newW != devCtx->desiredWidth || newH != devCtx->desiredHeight || newHz != devCtx->desiredRefreshHz) {
            devCtx->desiredWidth = newW;
            devCtx->desiredHeight = newH;
            devCtx->desiredRefreshHz = newHz;
            modesChanged = true;
        }
        if (newMaxW != devCtx->streamMaxWidth || newMaxH != devCtx->streamMaxHeight || newMaxHz != devCtx->maxRefreshHz) {
            devCtx->streamMaxWidth = newMaxW;
            devCtx->streamMaxHeight = newMaxH;
            devCtx->maxRefreshHz = newMaxHz;
            streamChanged = true;
        }

        if (cfg.desired_topology <= PNIB_TOPOLOGY_INTERNAL) {
            devCtx->desiredTopology = cfg.desired_topology;
        }
        devCtx->lastConfigSeq = cfg.config_seq;

        effW = devCtx->desiredWidth;
        effH = devCtx->desiredHeight;
        effHz = devCtx->desiredRefreshHz;

        if (writeTopology &&
            cfg.desired_topology >= PNIB_TOPOLOGY_CLONE &&
            cfg.desired_topology <= PNIB_TOPOLOGY_INTERNAL &&
            (curEpoch != devCtx->lastTopologyEpoch ||
             cfg.config_seq != devCtx->lastTopologyConfigSeq ||
             cfg.desired_topology != devCtx->lastWrittenTopology)) {
            shouldWriteTopo = true;
            devCtx->lastTopologyEpoch = curEpoch;
            devCtx->lastTopologyConfigSeq = cfg.config_seq;
            devCtx->lastWrittenTopology = cfg.desired_topology;
        }
    }

    if (notifyModes && modesChanged && devCtx->iddMonitor && devCtx->monitorArrived.load(std::memory_order_acquire)) {
        const auto modes = BuildPrioritizedModes(devCtx);
        std::vector<IDDCX_TARGET_MODE> targetModes(modes.size());
        for (size_t i = 0; i < modes.size(); ++i) {
            RtlZeroMemory(&targetModes[i], sizeof(IDDCX_TARGET_MODE));
            targetModes[i].Size = sizeof(IDDCX_TARGET_MODE);
            FillSignalInfo(
                targetModes[i].TargetVideoSignalInfo.targetVideoSignalInfo,
                modes[i].width,
                modes[i].height,
                modes[i].refreshHz,
                true
            );
            targetModes[i].RequiredBandwidth = targetModes[i].TargetVideoSignalInfo.targetVideoSignalInfo.pixelRate;
        }
        IDARG_IN_UPDATEMODES updateIn{};
        updateIn.Reason = IDDCX_UPDATE_REASON_CONFIGURATION_CONSTRAINTS;
        updateIn.TargetModeCount = static_cast<UINT>(targetModes.size());
        updateIn.pTargetModes = targetModes.data();
        const NTSTATUS updSt = IddCxMonitorUpdateModes(devCtx->iddMonitor, &updateIn);
        LogTrace(
            "ApplyRemoteDisplayConfig: IddCxMonitorUpdateModes %ux%u@%uHz seq=%u status=0x%08lx",
            effW,
            effH,
            effHz,
            static_cast<unsigned>(cfg.config_seq),
            static_cast<unsigned long>(updSt)
        );
    } else if (streamChanged) {
        LogTrace(
            "ApplyRemoteDisplayConfig: updated stream caps max=%ux%u@%uHz seq=%u",
            cfg.stream_max_width,
            cfg.stream_max_height,
            cfg.max_refresh_hz,
            static_cast<unsigned>(cfg.config_seq)
        );
    }

    if (shouldWriteTopo) {
        WriteTopologyIpc(curEpoch, cfg.config_seq, cfg.desired_topology, effW, effH, effHz);
    }
}

NTSTATUS ResetPipeAndResync(DeviceContext* devCtx, uint32_t newEpoch) {
    if (!devCtx || !devCtx->bulkOutPipe) {
        return STATUS_DEVICE_NOT_CONNECTED;
    }
    WDF_REQUEST_SEND_OPTIONS resetOpts;
    WDF_REQUEST_SEND_OPTIONS_INIT(&resetOpts, WDF_REQUEST_SEND_OPTION_TIMEOUT);
    WDF_REQUEST_SEND_OPTIONS_SET_TIMEOUT(&resetOpts, WDF_REL_TIMEOUT_IN_MS(1000));
    WdfWaitLockAcquire(devCtx->usbLock, nullptr);
    NTSTATUS resetStatus = WdfUsbTargetPipeResetSynchronously(devCtx->bulkOutPipe, nullptr, &resetOpts);
    WdfWaitLockRelease(devCtx->usbLock);
    if (!NT_SUCCESS(resetStatus)) {
        return resetStatus;
    }
    return SendVendorControl(
        devCtx,
        BmRequestHostToDevice,
        PNIB_REQ_RESYNC,
        0,
        &newEpoch,
        sizeof(newEpoch)
    );
}

DWORD WINAPI ControlPollThreadProc(LPVOID param) {
    auto* devCtx = static_cast<DeviceContext*>(param);
    if (!devCtx) {
        return 0;
    }

    LogTrace("ControlPollThreadProc: started");
    uint32_t pollCount = 0;

    for (;;) {
        const DWORD waitRes = WaitForSingleObject(devCtx->controlStopEvent, 250);
        if (waitRes == WAIT_OBJECT_0 || waitRes == WAIT_FAILED) {
            break;
        }
        if (!devCtx->usbReady.load(std::memory_order_acquire)) {
            continue;
        }

        ++pollCount;
        PnibDeviceStatus remoteSt{};
        if (!NT_SUCCESS(QueryRemoteStatus(devCtx, remoteSt))) {
            continue;
        }

        const uint32_t localEpoch = devCtx->connectionEpoch.load(std::memory_order_acquire);
        if (remoteSt.connection_epoch > localEpoch || remoteSt.baseline_complete == 0) {
            if (remoteSt.connection_epoch > localEpoch) {
                devCtx->connectionEpoch.store(remoteSt.connection_epoch, std::memory_order_release);
            }
            devCtx->remoteNeedsBaseline.store(true, std::memory_order_release);
        }

        uint8_t prevSeq = 0;
        uint8_t prevTopo = PNIB_TOPOLOGY_UNCHANGED;
        {
            std::lock_guard<std::mutex> lk(devCtx->configMutex);
            prevSeq = devCtx->lastConfigSeq;
            prevTopo = devCtx->lastStatusTopology;
            devCtx->lastStatusTopology = remoteSt.desired_topology;
        }

        const bool needConfigFetch =
            (remoteSt.config_seq != prevSeq) ||
            (remoteSt.desired_topology != prevTopo) ||
            (remoteSt.config_seq == 0 && (pollCount % 8u) == 1u) ||
            (pollCount == 1u);

        if (needConfigFetch) {
            PnibDisplayConfig cfg{};
            if (NT_SUCCESS(QueryRemoteConfig(devCtx, cfg))) {
                ApplyRemoteDisplayConfig(devCtx, cfg, true, true);
            }
        }
    }

    LogTrace("ControlPollThreadProc: exiting");
    return 0;
}

void StartControlPollThread(DeviceContext* devCtx) {
    if (!devCtx || devCtx->controlThread) {
        return;
    }
    if (!devCtx->controlStopEvent) {
        devCtx->controlStopEvent = CreateEventW(nullptr, TRUE, FALSE, nullptr);
        if (!devCtx->controlStopEvent) {
            return;
        }
    } else {
        ResetEvent(devCtx->controlStopEvent);
    }
    devCtx->controlThread = CreateThread(nullptr, 0, ControlPollThreadProc, devCtx, 0, nullptr);
    if (!devCtx->controlThread) {
        CloseHandle(devCtx->controlStopEvent);
        devCtx->controlStopEvent = nullptr;
    }
}

void StopControlPollThread(DeviceContext* devCtx) {
    if (!devCtx) {
        return;
    }
    if (devCtx->controlStopEvent) {
        SetEvent(devCtx->controlStopEvent);
    }
    if (devCtx->controlThread) {
        WaitForSingleObject(devCtx->controlThread, INFINITE);
        CloseHandle(devCtx->controlThread);
        devCtx->controlThread = nullptr;
    }
    if (devCtx->controlStopEvent) {
        CloseHandle(devCtx->controlStopEvent);
        devCtx->controlStopEvent = nullptr;
    }
}

bool EnsureD3DDevice(MonitorContext* monCtx) {
    if (monCtx->d3dDevice && monCtx->d3dContext) {
        return true;
    }

    ComPtr<IDXGIFactory1> factory;
    if (FAILED(CreateDXGIFactory1(__uuidof(IDXGIFactory1), reinterpret_cast<void**>(factory.GetAddressOf())))) {
        return false;
    }

    ComPtr<IDXGIAdapter1> chosenAdapter;
    for (UINT idx = 0;; ++idx) {
        ComPtr<IDXGIAdapter1> candidate;
        if (factory->EnumAdapters1(idx, candidate.GetAddressOf()) == DXGI_ERROR_NOT_FOUND) {
            break;
        }
        DXGI_ADAPTER_DESC1 desc{};
        if (SUCCEEDED(candidate->GetDesc1(&desc))) {
            if (desc.AdapterLuid.LowPart == monCtx->renderAdapterLuid.LowPart &&
                desc.AdapterLuid.HighPart == monCtx->renderAdapterLuid.HighPart) {
                chosenAdapter = candidate;
                break;
            }
        }
    }

    const D3D_DRIVER_TYPE drvType = chosenAdapter ? D3D_DRIVER_TYPE_UNKNOWN : D3D_DRIVER_TYPE_HARDWARE;
    UINT flags = D3D11_CREATE_DEVICE_BGRA_SUPPORT;
    D3D_FEATURE_LEVEL levels[] = {D3D_FEATURE_LEVEL_11_1, D3D_FEATURE_LEVEL_11_0, D3D_FEATURE_LEVEL_10_0};
    D3D_FEATURE_LEVEL achieved{};

    HRESULT hr = D3D11CreateDevice(
        chosenAdapter.Get(),
        drvType,
        nullptr,
        flags,
        levels,
        ARRAYSIZE(levels),
        D3D11_SDK_VERSION,
        monCtx->d3dDevice.ReleaseAndGetAddressOf(),
        &achieved,
        monCtx->d3dContext.ReleaseAndGetAddressOf()
    );
    if (FAILED(hr) && chosenAdapter) {
        hr = D3D11CreateDevice(
            nullptr,
            D3D_DRIVER_TYPE_WARP,
            nullptr,
            flags,
            levels,
            ARRAYSIZE(levels),
            D3D11_SDK_VERSION,
            monCtx->d3dDevice.ReleaseAndGetAddressOf(),
            &achieved,
            monCtx->d3dContext.ReleaseAndGetAddressOf()
        );
    }
    return SUCCEEDED(hr);
}

bool EnsureStagingTexture(MonitorContext* monCtx, uint32_t width, uint32_t height) {
    if (monCtx->stagingTex && monCtx->stagingWidth == width && monCtx->stagingHeight == height) {
        return true;
    }
    D3D11_TEXTURE2D_DESC desc{};
    desc.Width = width;
    desc.Height = height;
    desc.MipLevels = 1;
    desc.ArraySize = 1;
    desc.Format = DXGI_FORMAT_B8G8R8A8_UNORM;
    desc.SampleDesc.Count = 1;
    desc.Usage = D3D11_USAGE_STAGING;
    desc.CPUAccessFlags = D3D11_CPU_ACCESS_READ;

    if (FAILED(monCtx->d3dDevice->CreateTexture2D(&desc, nullptr, monCtx->stagingTex.ReleaseAndGetAddressOf()))) {
        return false;
    }
    monCtx->stagingWidth = width;
    monCtx->stagingHeight = height;
    return true;
}

bool EnsureOutputBuffers(MonitorContext* monCtx, uint32_t outW, uint32_t outH) {
    if (outW == 0 || outH == 0) {
        return false;
    }
    const size_t expectedBytes = static_cast<size_t>(outW) * outH * 4u;
    if (monCtx->outWidth == outW && monCtx->outHeight == outH &&
        monCtx->prevBgraFrame.size() == expectedBytes) {
        return true;
    }
    monCtx->outWidth = outW;
    monCtx->outHeight = outH;
    monCtx->prevBgraFrame.assign(expectedBytes, 0);
    monCtx->downscaledBgra.resize(expectedBytes);
    monCtx->baselineSent.store(false, std::memory_order_release);
    monCtx->hasValidFrame = false;
    return true;
}

bool EnsureDownscaleLut(MonitorContext* monCtx, uint32_t srcW, uint32_t srcH, uint32_t dstW, uint32_t dstH) {
    if (!monCtx || srcW == 0 || srcH == 0 || dstW == 0 || dstH == 0) {
        return false;
    }
    if (monCtx->lutSrcWidth == srcW && monCtx->lutSrcHeight == srcH &&
        monCtx->lutDstWidth == dstW && monCtx->lutDstHeight == dstH &&
        monCtx->lutX.size() == dstW && monCtx->lutY.size() == dstH) {
        return true;
    }

    monCtx->lutX.resize(dstW);
    const uint64_t maxXScaled = static_cast<uint64_t>(srcW - 1u) * 256u;
    for (uint32_t dx = 0; dx < dstW; ++dx) {
        const uint64_t num = (static_cast<uint64_t>(dx) * 2u + 1u) * srcW * 128u;
        uint64_t fx = num / dstW;
        fx = (fx > 128u) ? (fx - 128u) : 0u;
        if (fx > maxXScaled) {
            fx = maxXScaled;
        }
        const uint32_t x0 = static_cast<uint32_t>(fx >> 8);
        const uint32_t x1 = (x0 + 1u < srcW) ? (x0 + 1u) : x0;
        monCtx->lutX[dx] = MonitorContext::DownscaleSample{x0, x1, static_cast<uint32_t>(fx & 0xFFu)};
    }

    monCtx->lutY.resize(dstH);
    const uint64_t maxYScaled = static_cast<uint64_t>(srcH - 1u) * 256u;
    for (uint32_t dy = 0; dy < dstH; ++dy) {
        const uint64_t num = (static_cast<uint64_t>(dy) * 2u + 1u) * srcH * 128u;
        uint64_t fy = num / dstH;
        fy = (fy > 128u) ? (fy - 128u) : 0u;
        if (fy > maxYScaled) {
            fy = maxYScaled;
        }
        const uint32_t y0 = static_cast<uint32_t>(fy >> 8);
        const uint32_t y1 = (y0 + 1u < srcH) ? (y0 + 1u) : y0;
        monCtx->lutY[dy] = MonitorContext::DownscaleSample{y0, y1, static_cast<uint32_t>(fy & 0xFFu)};
    }

    monCtx->lutSrcWidth = srcW;
    monCtx->lutSrcHeight = srcH;
    monCtx->lutDstWidth = dstW;
    monCtx->lutDstHeight = dstH;
    return true;
}

void DownscaleBgraBilinearCached(
    MonitorContext* monCtx,
    const uint8_t* srcBgra,
    uint32_t srcPitch,
    uint32_t srcW,
    uint32_t srcH,
    uint8_t* dstBgra,
    uint32_t dstW,
    uint32_t dstH
) {
    if (!srcBgra || !dstBgra || !EnsureDownscaleLut(monCtx, srcW, srcH, dstW, dstH)) {
        return;
    }

    const auto* xPtr = monCtx->lutX.data();
    for (uint32_t dy = 0; dy < dstH; ++dy) {
        const auto& ys = monCtx->lutY[dy];
        const uint32_t wy = ys.w;
        const uint32_t invWy = 256u - wy;

        const uint8_t* row0 = srcBgra + static_cast<size_t>(ys.i0) * srcPitch;
        const uint8_t* row1 = srcBgra + static_cast<size_t>(ys.i1) * srcPitch;
        uint8_t* dstRow = dstBgra + static_cast<size_t>(dy) * dstW * 4u;

        for (uint32_t dx = 0; dx < dstW; ++dx) {
            const auto& xs = xPtr[dx];
            const uint32_t invWx = 256u - xs.w;
            const uint32_t w00 = invWx * invWy;
            const uint32_t w10 = xs.w * invWy;
            const uint32_t w01 = invWx * wy;
            const uint32_t w11 = xs.w * wy;

            const uint8_t* p00 = row0 + static_cast<size_t>(xs.i0) * 4u;
            const uint8_t* p10 = row0 + static_cast<size_t>(xs.i1) * 4u;
            const uint8_t* p01 = row1 + static_cast<size_t>(xs.i0) * 4u;
            const uint8_t* p11 = row1 + static_cast<size_t>(xs.i1) * 4u;

            uint8_t* outPx = dstRow + static_cast<size_t>(dx) * 4u;
            outPx[0] = static_cast<uint8_t>((p00[0] * w00 + p10[0] * w10 + p01[0] * w01 + p11[0] * w11 + 32768u) >> 16);
            outPx[1] = static_cast<uint8_t>((p00[1] * w00 + p10[1] * w10 + p01[1] * w01 + p11[1] * w11 + 32768u) >> 16);
            outPx[2] = static_cast<uint8_t>((p00[2] * w00 + p10[2] * w10 + p01[2] * w01 + p11[2] * w11 + 32768u) >> 16);
            outPx[3] = 0xFFu;
        }
    }
}

bool TryGpuDownscale(
    MonitorContext* monCtx,
    ID3D11Texture2D* srcTex,
    uint32_t srcW,
    uint32_t srcH,
    uint32_t dstW,
    uint32_t dstH
) {
    if (!monCtx || !srcTex || monCtx->gpuScalerFailed || !monCtx->d3dDevice || !monCtx->d3dContext) {
        return false;
    }

    if (!monCtx->videoDevice) {
        if (FAILED(monCtx->d3dDevice.As(&monCtx->videoDevice)) || !monCtx->videoDevice) {
            monCtx->gpuScalerFailed = true;
            return false;
        }
    }
    if (!monCtx->videoContext) {
        if (FAILED(monCtx->d3dContext.As(&monCtx->videoContext)) || !monCtx->videoContext) {
            monCtx->gpuScalerFailed = true;
            return false;
        }
    }

    if (!monCtx->vpEnum || !monCtx->videoProc || !monCtx->gpuScaledTex ||
        monCtx->vpSrcWidth != srcW || monCtx->vpSrcHeight != srcH ||
        monCtx->vpDstWidth != dstW || monCtx->vpDstHeight != dstH) {
        monCtx->vpEnum.Reset();
        monCtx->videoProc.Reset();
        monCtx->gpuScaledTex.Reset();
        monCtx->gpuSrcTex.Reset();

        D3D11_VIDEO_PROCESSOR_CONTENT_DESC contentDesc{};
        contentDesc.InputFrameFormat = D3D11_VIDEO_FRAME_FORMAT_PROGRESSIVE;
        contentDesc.InputWidth = srcW;
        contentDesc.InputHeight = srcH;
        contentDesc.OutputWidth = dstW;
        contentDesc.OutputHeight = dstH;
        contentDesc.Usage = D3D11_VIDEO_USAGE_OPTIMAL_SPEED;

        if (FAILED(monCtx->videoDevice->CreateVideoProcessorEnumerator(&contentDesc, monCtx->vpEnum.ReleaseAndGetAddressOf()))) {
            monCtx->gpuScalerFailed = true;
            return false;
        }
        if (FAILED(monCtx->videoDevice->CreateVideoProcessor(monCtx->vpEnum.Get(), 0u, monCtx->videoProc.ReleaseAndGetAddressOf()))) {
            monCtx->vpEnum.Reset();
            monCtx->gpuScalerFailed = true;
            return false;
        }

        D3D11_TEXTURE2D_DESC outDesc{};
        outDesc.Width = dstW;
        outDesc.Height = dstH;
        outDesc.MipLevels = 1;
        outDesc.ArraySize = 1;
        outDesc.Format = DXGI_FORMAT_B8G8R8A8_UNORM;
        outDesc.SampleDesc.Count = 1;
        outDesc.Usage = D3D11_USAGE_DEFAULT;
        outDesc.BindFlags = D3D11_BIND_RENDER_TARGET;
        if (FAILED(monCtx->d3dDevice->CreateTexture2D(&outDesc, nullptr, monCtx->gpuScaledTex.ReleaseAndGetAddressOf()))) {
            monCtx->vpEnum.Reset();
            monCtx->videoProc.Reset();
            monCtx->gpuScalerFailed = true;
            return false;
        }

        D3D11_TEXTURE2D_DESC inDesc{};
        inDesc.Width = srcW;
        inDesc.Height = srcH;
        inDesc.MipLevels = 1;
        inDesc.ArraySize = 1;
        inDesc.Format = DXGI_FORMAT_B8G8R8A8_UNORM;
        inDesc.SampleDesc.Count = 1;
        inDesc.Usage = D3D11_USAGE_DEFAULT;
        inDesc.BindFlags = D3D11_BIND_SHADER_RESOURCE;
        monCtx->d3dDevice->CreateTexture2D(&inDesc, nullptr, monCtx->gpuSrcTex.ReleaseAndGetAddressOf());

        monCtx->vpSrcWidth = srcW;
        monCtx->vpSrcHeight = srcH;
        monCtx->vpDstWidth = dstW;
        monCtx->vpDstHeight = dstH;
    }

    D3D11_VIDEO_PROCESSOR_INPUT_VIEW_DESC inViewDesc{};
    inViewDesc.FourCC = 0;
    inViewDesc.ViewDimension = D3D11_VPIV_DIMENSION_TEXTURE2D;
    inViewDesc.Texture2D.MipSlice = 0;
    inViewDesc.Texture2D.ArraySlice = 0;

    ComPtr<ID3D11VideoProcessorInputView> inView;
    HRESULT hrIn = monCtx->videoDevice->CreateVideoProcessorInputView(
        srcTex,
        monCtx->vpEnum.Get(),
        &inViewDesc,
        inView.GetAddressOf()
    );
    if (FAILED(hrIn) && monCtx->gpuSrcTex) {
        monCtx->d3dContext->CopyResource(monCtx->gpuSrcTex.Get(), srcTex);
        hrIn = monCtx->videoDevice->CreateVideoProcessorInputView(
            monCtx->gpuSrcTex.Get(),
            monCtx->vpEnum.Get(),
            &inViewDesc,
            inView.GetAddressOf()
        );
    }
    if (FAILED(hrIn) || !inView) {
        monCtx->gpuScalerFailed = true;
        return false;
    }

    D3D11_VIDEO_PROCESSOR_OUTPUT_VIEW_DESC outViewDesc{};
    outViewDesc.ViewDimension = D3D11_VPOV_DIMENSION_TEXTURE2D;
    outViewDesc.Texture2D.MipSlice = 0;

    ComPtr<ID3D11VideoProcessorOutputView> outView;
    if (FAILED(monCtx->videoDevice->CreateVideoProcessorOutputView(
            monCtx->gpuScaledTex.Get(),
            monCtx->vpEnum.Get(),
            &outViewDesc,
            outView.GetAddressOf()
        )) || !outView) {
        monCtx->gpuScalerFailed = true;
        return false;
    }

    RECT srcRect{0, 0, static_cast<LONG>(srcW), static_cast<LONG>(srcH)};
    RECT dstRect{0, 0, static_cast<LONG>(dstW), static_cast<LONG>(dstH)};
    monCtx->videoContext->VideoProcessorSetStreamFrameFormat(monCtx->videoProc.Get(), 0u, D3D11_VIDEO_FRAME_FORMAT_PROGRESSIVE);
    monCtx->videoContext->VideoProcessorSetStreamSourceRect(monCtx->videoProc.Get(), 0u, TRUE, &srcRect);
    monCtx->videoContext->VideoProcessorSetStreamDestRect(monCtx->videoProc.Get(), 0u, TRUE, &dstRect);
    monCtx->videoContext->VideoProcessorSetOutputTargetRect(monCtx->videoProc.Get(), TRUE, &dstRect);

    D3D11_VIDEO_PROCESSOR_STREAM stream{};
    stream.Enable = TRUE;
    stream.OutputIndex = 0;
    stream.InputFrameOrField = 0;
    stream.pInputSurface = inView.Get();

    if (FAILED(monCtx->videoContext->VideoProcessorBlt(monCtx->videoProc.Get(), outView.Get(), 0u, 1u, &stream))) {
        monCtx->gpuScalerFailed = true;
        return false;
    }
    if (!EnsureStagingTexture(monCtx, dstW, dstH)) {
        return false;
    }
    monCtx->d3dContext->CopyResource(monCtx->stagingTex.Get(), monCtx->gpuScaledTex.Get());
    return true;
}

void ComputeDirtyBounds(
    const uint8_t* currBgra,
    uint32_t currPitch,
    std::vector<uint8_t>& prevBgra,
    uint32_t width,
    uint32_t height,
    bool forceFull,
    uint16_t& outX,
    uint16_t& outY,
    uint16_t& outW,
    uint16_t& outH,
    bool& outChanged
) {
    if (forceFull || prevBgra.size() != static_cast<size_t>(width) * height * 4u) {
        prevBgra.resize(static_cast<size_t>(width) * height * 4u);
        for (uint32_t row = 0; row < height; ++row) {
            std::memcpy(prevBgra.data() + static_cast<size_t>(row) * width * 4u, currBgra + static_cast<size_t>(row) * currPitch, width * 4u);
        }
        outX = 0;
        outY = 0;
        outW = static_cast<uint16_t>(width);
        outH = static_cast<uint16_t>(height);
        outChanged = true;
        return;
    }

    uint32_t minX = width;
    uint32_t minY = height;
    uint32_t maxX = 0;
    uint32_t maxY = 0;
    bool anyDiff = false;

    for (uint32_t y = 0; y < height; ++y) {
        const uint32_t* cRow = reinterpret_cast<const uint32_t*>(currBgra + static_cast<size_t>(y) * currPitch);
        uint32_t* pRow = reinterpret_cast<uint32_t*>(prevBgra.data() + static_cast<size_t>(y) * width * 4u);
        if (std::memcmp(cRow, pRow, width * 4u) == 0) {
            continue;
        }
        for (uint32_t x = 0; x < width; ++x) {
            if ((cRow[x] & 0x00FFFFFFu) != (pRow[x] & 0x00FFFFFFu)) {
                anyDiff = true;
                if (x < minX) minX = x;
                if (x > maxX) maxX = x;
                if (y < minY) minY = y;
                if (y > maxY) maxY = y;
            }
            pRow[x] = cRow[x];
        }
    }

    if (!anyDiff) {
        outChanged = false;
        return;
    }

    outX = static_cast<uint16_t>(minX);
    outY = static_cast<uint16_t>(minY);
    outW = static_cast<uint16_t>(maxX - minX + 1u);
    outH = static_cast<uint16_t>(maxY - minY + 1u);
    outChanged = true;
}

void EncodeRectRgb565(
    const uint8_t* bgraBase,
    uint32_t pitch,
    uint16_t x,
    uint16_t y,
    uint16_t w,
    uint16_t h,
    uint8_t* dstRgb565
) {
    size_t outIdx = 0;
    for (uint16_t row = 0; row < h; ++row) {
        const uint8_t* srcRow = bgraBase + static_cast<size_t>(y + row) * pitch + static_cast<size_t>(x) * 4u;
        for (uint16_t col = 0; col < w; ++col) {
            const uint8_t b = srcRow[col * 4u + 0u];
            const uint8_t g = srcRow[col * 4u + 1u];
            const uint8_t r = srcRow[col * 4u + 2u];
            const uint16_t rgb565 = static_cast<uint16_t>(
                ((static_cast<uint16_t>(r) & 0xF8u) << 8) |
                ((static_cast<uint16_t>(g) & 0xFCu) << 3) |
                (static_cast<uint16_t>(b) >> 3)
            );
            dstRgb565[outIdx++] = static_cast<uint8_t>(rgb565 & 0xFFu);
            dstRgb565[outIdx++] = static_cast<uint8_t>((rgb565 >> 8) & 0xFFu);
        }
    }
}

bool EncodeBgraToJpegWic(
    IWICImagingFactory* factory,
    const uint8_t* bgra,
    uint32_t width,
    uint32_t height,
    float quality,
    std::vector<uint8_t>& outJpeg
) {
    outJpeg.clear();
    if (!factory || !bgra || width == 0 || height == 0) {
        return false;
    }

    ComPtr<IStream> memStream;
    if (FAILED(CreateStreamOnHGlobal(nullptr, TRUE, memStream.GetAddressOf())) || !memStream) {
        return false;
    }

    ComPtr<IWICBitmapEncoder> encoder;
    if (FAILED(factory->CreateEncoder(GUID_ContainerFormatJpeg, nullptr, encoder.GetAddressOf())) || !encoder) {
        return false;
    }
    if (FAILED(encoder->Initialize(memStream.Get(), WICBitmapEncoderNoCache))) {
        return false;
    }

    ComPtr<IWICBitmapFrameEncode> frameEncode;
    ComPtr<IPropertyBag2> propBag;
    if (FAILED(encoder->CreateNewFrame(frameEncode.GetAddressOf(), propBag.GetAddressOf())) || !frameEncode) {
        return false;
    }

    if (propBag) {
        PROPBAG2 opt{};
        opt.pstrName = const_cast<LPOLESTR>(L"ImageQuality");
        VARIANT var{};
        VariantInit(&var);
        var.vt = VT_R4;
        var.fltVal = quality;
        propBag->Write(1, &opt, &var);
        VariantClear(&var);
    }

    if (FAILED(frameEncode->Initialize(propBag.Get()))) {
        return false;
    }
    if (FAILED(frameEncode->SetSize(width, height))) {
        return false;
    }

    WICPixelFormatGUID pixFmt = GUID_WICPixelFormat24bppBGR;
    frameEncode->SetPixelFormat(&pixFmt);

    const UINT stride = width * 4u;
    const UINT bufSize = stride * height;
    ComPtr<IWICBitmap> memBitmap;
    if (FAILED(factory->CreateBitmapFromMemory(
            width,
            height,
            GUID_WICPixelFormat32bppBGRA,
            stride,
            bufSize,
            const_cast<BYTE*>(bgra),
            memBitmap.GetAddressOf()
        )) || !memBitmap) {
        return false;
    }

    if (FAILED(frameEncode->WriteSource(memBitmap.Get(), nullptr))) {
        return false;
    }
    if (FAILED(frameEncode->Commit()) || FAILED(encoder->Commit())) {
        return false;
    }

    STATSTG st{};
    if (FAILED(memStream->Stat(&st, STATFLAG_NONAME)) || st.cbSize.QuadPart == 0 ||
        st.cbSize.QuadPart > PNIB_MAX_PAYLOAD_BYTES) {
        return false;
    }

    LARGE_INTEGER zero{};
    if (FAILED(memStream->Seek(zero, STREAM_SEEK_SET, nullptr))) {
        return false;
    }

    const ULONG jpegBytes = static_cast<ULONG>(st.cbSize.QuadPart);
    outJpeg.resize(jpegBytes);
    ULONG bytesRead = 0;
    if (FAILED(memStream->Read(outJpeg.data(), jpegBytes, &bytesRead)) || bytesRead != jpegBytes) {
        outJpeg.clear();
        return false;
    }
    return true;
}

DWORD WINAPI UsbSendThreadProc(LPVOID param) {
    auto* monCtx = static_cast<MonitorContext*>(param);
    if (!monCtx || !monCtx->deviceCtx) {
        return 0;
    }

    SetThreadPriority(GetCurrentThread(), THREAD_PRIORITY_BELOW_NORMAL);
    const HRESULT hrCom = CoInitializeEx(nullptr, COINIT_MULTITHREADED);
    ComPtr<IWICImagingFactory> wicFactory;
    if (SUCCEEDED(hrCom) || hrCom == RPC_E_CHANGED_MODE) {
        const HRESULT hrWic = CoCreateInstance(
            CLSID_WICImagingFactory,
            nullptr,
            CLSCTX_INPROC_SERVER,
            IID_PPV_ARGS(wicFactory.GetAddressOf())
        );
        if (FAILED(hrWic)) {
            wicFactory.Reset();
        }
    }
    bool useJpeg = (wicFactory != nullptr);
    LogTrace("UsbSendThreadProc: started (mode=%s)", useJpeg ? "WIC_JPEG" : "RGB565_FALLBACK");

    HANDLE waitHandles[2] = {monCtx->stopEvent, monCtx->pendingFrameEvent};
    std::vector<uint8_t> workBgra;

    for (;;) {
        const DWORD waitRes = WaitForMultipleObjects(2, waitHandles, FALSE, 250);
        if (waitRes == WAIT_OBJECT_0 || waitRes == WAIT_FAILED) {
            break;
        }

        if (monCtx->deviceCtx->remoteNeedsBaseline.exchange(false, std::memory_order_acq_rel)) {
            if (monCtx->baselineSent.load(std::memory_order_acquire)) {
                LogTrace("UsbSendThreadProc: remote requested baseline resend");
                monCtx->baselineSent.store(false, std::memory_order_release);
            }
        }

        uint32_t outW = 0;
        uint32_t outH = 0;
        uint32_t srcW = 0;
        uint32_t srcH = 0;
        uint32_t effHz = 60u;
        bool haveNewFrame = false;

        {
            std::lock_guard<std::mutex> lk(monCtx->pendingMutex);
            if (monCtx->pendingReady && !monCtx->pendingBgra.empty() && monCtx->pendingWidth > 0 && monCtx->pendingHeight > 0) {
                workBgra.swap(monCtx->pendingBgra);
                outW = monCtx->pendingWidth;
                outH = monCtx->pendingHeight;
                srcW = monCtx->pendingSrcWidth;
                srcH = monCtx->pendingSrcHeight;
                effHz = monCtx->pendingRefreshHz;
                monCtx->pendingReady = false;
                haveNewFrame = true;
            }
        }

        if (!haveNewFrame) {
            if (!monCtx->baselineSent.load(std::memory_order_acquire) && monCtx->hasValidFrame &&
                monCtx->outWidth > 0 && monCtx->outHeight > 0 &&
                monCtx->prevBgraFrame.size() == static_cast<size_t>(monCtx->outWidth) * monCtx->outHeight * 4u) {
                bool okEncoded = false;
                uint16_t sendFlags = 0;
                uint32_t payloadBytes = 0;
                if (useJpeg && EncodeBgraToJpegWic(
                        wicFactory.Get(),
                        monCtx->prevBgraFrame.data(),
                        monCtx->outWidth,
                        monCtx->outHeight,
                        0.74f,
                        monCtx->jpegEncodeBuf
                    )) {
                    payloadBytes = static_cast<uint32_t>(monCtx->jpegEncodeBuf.size());
                    sendFlags = static_cast<uint16_t>(PNIB_FLAG_JPEG | PNIB_FLAG_FULL_BASELINE);
                    monCtx->transferBuf.resize(sizeof(PnibFrameHeader) + payloadBytes);
                    std::memcpy(monCtx->transferBuf.data() + sizeof(PnibFrameHeader), monCtx->jpegEncodeBuf.data(), payloadBytes);
                    okEncoded = true;
                } else {
                    payloadBytes = monCtx->outWidth * monCtx->outHeight * 2u;
                    if (payloadBytes <= PNIB_MAX_PAYLOAD_BYTES) {
                        sendFlags = static_cast<uint16_t>(PNIB_FLAG_RGB565 | PNIB_FLAG_FULL_BASELINE);
                        monCtx->transferBuf.resize(sizeof(PnibFrameHeader) + payloadBytes);
                        EncodeRectRgb565(
                            monCtx->prevBgraFrame.data(),
                            monCtx->outWidth * 4u,
                            0,
                            0,
                            static_cast<uint16_t>(monCtx->outWidth),
                            static_cast<uint16_t>(monCtx->outHeight),
                            monCtx->transferBuf.data() + sizeof(PnibFrameHeader)
                        );
                        okEncoded = true;
                    }
                }
                if (okEncoded) {
                    auto* hdr = reinterpret_cast<PnibFrameHeader*>(monCtx->transferBuf.data());
                    hdr->magic = PNIB_MAGIC_LE;
                    hdr->version = PNIB_PROTOCOL_VERSION;
                    hdr->flags = sendFlags;
                    hdr->connection_epoch = monCtx->deviceCtx->connectionEpoch.load(std::memory_order_acquire);
                    hdr->frame_seq = ++monCtx->frameSeq;
                    hdr->x = 0;
                    hdr->y = 0;
                    hdr->w = static_cast<uint16_t>(monCtx->outWidth);
                    hdr->h = static_cast<uint16_t>(monCtx->outHeight);
                    hdr->display_w = static_cast<uint16_t>(monCtx->outWidth);
                    hdr->display_h = static_cast<uint16_t>(monCtx->outHeight);
                    hdr->payload_len = payloadBytes;

                    const NTSTATUS resendStatus = SendBulkOutPacket(
                        monCtx->deviceCtx,
                        monCtx->transferBuf.data(),
                        monCtx->transferBuf.size()
                    );
                    if (NT_SUCCESS(resendStatus)) {
                        monCtx->baselineSent.store(true, std::memory_order_release);
                        LogTrace(
                            "UsbSendThreadProc: resent static FULL_BASELINE epoch=%u seq=%u %ux%u (%u bytes)",
                            hdr->connection_epoch,
                            hdr->frame_seq,
                            hdr->display_w,
                            hdr->display_h,
                            hdr->payload_len
                        );
                    }
                }
            }
            continue;
        }

        if (!EnsureOutputBuffers(monCtx, outW, outH)) {
            continue;
        }

        const uint16_t desiredWireFlag = useJpeg ? PNIB_FLAG_JPEG : PNIB_FLAG_RGB565;
        if (outW != monCtx->lastWireWidth || outH != monCtx->lastWireHeight || desiredWireFlag != monCtx->lastWireFlags) {
            const bool alreadyHasBaseline = monCtx->baselineSent.load(std::memory_order_acquire);
            const uint32_t modeEpoch = (monCtx->lastWireWidth == 0 && !alreadyHasBaseline)
                ? monCtx->deviceCtx->connectionEpoch.load(std::memory_order_acquire)
                : (monCtx->deviceCtx->connectionEpoch.fetch_add(1u, std::memory_order_acq_rel) + 1u);
            monCtx->lastWireWidth = outW;
            monCtx->lastWireHeight = outH;
            monCtx->lastWireFlags = desiredWireFlag;
            monCtx->frameSeq = 0;
            monCtx->baselineSent.store(false, std::memory_order_release);

            PnibSetModeReq modeReq{};
            modeReq.width = static_cast<uint16_t>(outW);
            modeReq.height = static_cast<uint16_t>(outH);
            modeReq.refresh_hz = static_cast<uint16_t>(effHz);
            modeReq.pixel_format_flags = desiredWireFlag;
            modeReq.connection_epoch = modeEpoch;
            const NTSTATUS modeSt = SendVendorControl(
                monCtx->deviceCtx,
                BmRequestHostToDevice,
                PNIB_REQ_SET_MODE,
                0,
                &modeReq,
                sizeof(modeReq)
            );
            LogTrace(
                "UsbSendThreadProc: SET_MODE src=%ux%u -> wire=%ux%u@%uHz fmt=0x%04x epoch=%u status=0x%08lx",
                srcW,
                srcH,
                outW,
                outH,
                modeReq.refresh_hz,
                desiredWireFlag,
                modeReq.connection_epoch,
                static_cast<unsigned long>(modeSt)
            );
        }

        const bool forceFull = !monCtx->baselineSent.load(std::memory_order_acquire);
        bool sentHandled = false;
        if (useJpeg) {
            const size_t frameBytes = static_cast<size_t>(outW) * outH * 4u;
            const bool frameChanged = forceFull || !monCtx->hasValidFrame ||
                monCtx->prevBgraFrame.size() != frameBytes ||
                (std::memcmp(workBgra.data(), monCtx->prevBgraFrame.data(), frameBytes) != 0);
            if (!frameChanged) {
                continue;
            }
            if (EncodeBgraToJpegWic(
                    wicFactory.Get(),
                    workBgra.data(),
                    outW,
                    outH,
                    0.74f,
                    monCtx->jpegEncodeBuf
                )) {
                monCtx->prevBgraFrame.swap(workBgra);
                monCtx->hasValidFrame = true;

                const uint32_t payloadBytes = static_cast<uint32_t>(monCtx->jpegEncodeBuf.size());
                monCtx->transferBuf.resize(sizeof(PnibFrameHeader) + payloadBytes);
                auto* hdr = reinterpret_cast<PnibFrameHeader*>(monCtx->transferBuf.data());
                hdr->magic = PNIB_MAGIC_LE;
                hdr->version = PNIB_PROTOCOL_VERSION;
                hdr->flags = static_cast<uint16_t>(PNIB_FLAG_JPEG | PNIB_FLAG_FULL_BASELINE);
                hdr->connection_epoch = monCtx->deviceCtx->connectionEpoch.load(std::memory_order_acquire);
                hdr->frame_seq = ++monCtx->frameSeq;
                hdr->x = 0;
                hdr->y = 0;
                hdr->w = static_cast<uint16_t>(outW);
                hdr->h = static_cast<uint16_t>(outH);
                hdr->display_w = static_cast<uint16_t>(outW);
                hdr->display_h = static_cast<uint16_t>(outH);
                hdr->payload_len = payloadBytes;
                std::memcpy(monCtx->transferBuf.data() + sizeof(PnibFrameHeader), monCtx->jpegEncodeBuf.data(), payloadBytes);

                const NTSTATUS sendStatus = SendBulkOutPacket(
                    monCtx->deviceCtx,
                    monCtx->transferBuf.data(),
                    monCtx->transferBuf.size()
                );
                if (NT_SUCCESS(sendStatus)) {
                    if (forceFull) {
                        monCtx->baselineSent.store(true, std::memory_order_release);
                        LogTrace(
                            "UsbSendThreadProc: sent WIC_JPEG FULL_BASELINE epoch=%u seq=%u %ux%u (src=%ux%u, %u bytes)",
                            hdr->connection_epoch,
                            hdr->frame_seq,
                            hdr->display_w,
                            hdr->display_h,
                            srcW,
                            srcH,
                            hdr->payload_len
                        );
                    }
                } else {
                    LogTrace(
                        "UsbSendThreadProc: Bulk OUT failed status=0x%08lx, resyncing",
                        static_cast<unsigned long>(sendStatus)
                    );
                    const uint32_t nextEpoch =
                        monCtx->deviceCtx->connectionEpoch.fetch_add(1, std::memory_order_acq_rel) + 1u;
                    monCtx->baselineSent.store(false, std::memory_order_release);
                    monCtx->frameSeq = 0;
                    ResetPipeAndResync(monCtx->deviceCtx, nextEpoch);
                }
                sentHandled = true;
            } else {
                LogTrace("UsbSendThreadProc: WIC JPEG encode failed, falling back to RGB565");
                useJpeg = false;
                monCtx->lastWireFlags = PNIB_FLAG_RGB565;
                const uint32_t fbEpoch = monCtx->deviceCtx->connectionEpoch.fetch_add(1u, std::memory_order_acq_rel) + 1u;
                monCtx->baselineSent.store(false, std::memory_order_release);
                monCtx->frameSeq = 0;
                PnibSetModeReq fbMode{};
                fbMode.width = static_cast<uint16_t>(outW);
                fbMode.height = static_cast<uint16_t>(outH);
                fbMode.refresh_hz = static_cast<uint16_t>(effHz);
                fbMode.pixel_format_flags = PNIB_FLAG_RGB565;
                fbMode.connection_epoch = fbEpoch;
                SendVendorControl(monCtx->deviceCtx, BmRequestHostToDevice, PNIB_REQ_SET_MODE, 0, &fbMode, sizeof(fbMode));
            }
        }
        if (sentHandled) {
            continue;
        }

        uint16_t rx = 0, ry = 0, rw = 0, rh = 0;
        bool changed = false;
        ComputeDirtyBounds(
            workBgra.data(),
            outW * 4u,
            monCtx->prevBgraFrame,
            outW,
            outH,
            forceFull,
            rx,
            ry,
            rw,
            rh,
            changed
        );
        monCtx->hasValidFrame = true;

        if (!changed || rw == 0 || rh == 0) {
            continue;
        }

        const uint32_t payloadBytes = static_cast<uint32_t>(rw) * rh * 2u;
        if (payloadBytes > PNIB_MAX_PAYLOAD_BYTES) {
            continue;
        }

        monCtx->transferBuf.resize(sizeof(PnibFrameHeader) + payloadBytes);
        auto* hdr = reinterpret_cast<PnibFrameHeader*>(monCtx->transferBuf.data());
        hdr->magic = PNIB_MAGIC_LE;
        hdr->version = PNIB_PROTOCOL_VERSION;
        hdr->flags = static_cast<uint16_t>(
            PNIB_FLAG_RGB565 | (forceFull ? PNIB_FLAG_FULL_BASELINE : 0u)
        );
        hdr->connection_epoch = monCtx->deviceCtx->connectionEpoch.load(std::memory_order_acquire);
        hdr->frame_seq = ++monCtx->frameSeq;
        hdr->x = rx;
        hdr->y = ry;
        hdr->w = rw;
        hdr->h = rh;
        hdr->display_w = static_cast<uint16_t>(outW);
        hdr->display_h = static_cast<uint16_t>(outH);
        hdr->payload_len = payloadBytes;

        EncodeRectRgb565(
            workBgra.data(),
            outW * 4u,
            rx,
            ry,
            rw,
            rh,
            monCtx->transferBuf.data() + sizeof(PnibFrameHeader)
        );

        const NTSTATUS sendStatus = SendBulkOutPacket(
            monCtx->deviceCtx,
            monCtx->transferBuf.data(),
            monCtx->transferBuf.size()
        );
        if (NT_SUCCESS(sendStatus)) {
            if (forceFull) {
                monCtx->baselineSent.store(true, std::memory_order_release);
                LogTrace(
                    "UsbSendThreadProc: sent FULL_BASELINE epoch=%u seq=%u %ux%u (src=%ux%u, %u bytes)",
                    hdr->connection_epoch,
                    hdr->frame_seq,
                    hdr->display_w,
                    hdr->display_h,
                    srcW,
                    srcH,
                    hdr->payload_len
                );
            }
        } else {
            LogTrace(
                "UsbSendThreadProc: Bulk OUT failed status=0x%08lx, resyncing",
                static_cast<unsigned long>(sendStatus)
            );
            const uint32_t nextEpoch =
                monCtx->deviceCtx->connectionEpoch.fetch_add(1, std::memory_order_acq_rel) + 1u;
            monCtx->baselineSent.store(false, std::memory_order_release);
            monCtx->frameSeq = 0;
            ResetPipeAndResync(monCtx->deviceCtx, nextEpoch);
        }
    }

    wicFactory.Reset();
    if (SUCCEEDED(hrCom)) {
        CoUninitialize();
    }
    LogTrace("UsbSendThreadProc: exiting");
    return 0;
}

DWORD WINAPI SwapChainThreadProc(LPVOID param) {
    auto* monCtx = static_cast<MonitorContext*>(param);
    if (!monCtx || !monCtx->deviceCtx) {
        return 0;
    }

    if (!EnsureD3DDevice(monCtx)) {
        LogTrace("SwapChainThreadProc: EnsureD3DDevice failed");
        return 1;
    }

    IDARG_IN_SWAPCHAINSETDEVICE setDev{};
    ComPtr<IDXGIDevice> dxgiDevice;
    if (FAILED(monCtx->d3dDevice.As(&dxgiDevice))) {
        LogTrace("SwapChainThreadProc: d3dDevice.As(IDXGIDevice) failed");
        return 1;
    }
    setDev.pDevice = dxgiDevice.Get();
    HRESULT hrSetDev = IddCxSwapChainSetDevice(monCtx->swapChain, &setDev);
    if (FAILED(hrSetDev)) {
        LogTrace("SwapChainThreadProc: IddCxSwapChainSetDevice failed hr=0x%08lx", static_cast<unsigned long>(hrSetDev));
        return 1;
    }
    LogTrace("SwapChainThreadProc: started %ux%u (async GPU/USB decoupling active)", monCtx->activeWidth, monCtx->activeHeight);

    HANDLE waitHandles[2] = {monCtx->stopEvent, monCtx->newFrameEvent};
    ULONGLONG lastCaptureMs = 0;
    std::vector<uint8_t> stagingCopyBuf;

    for (;;) {
        const DWORD waitRes = WaitForMultipleObjects(2, waitHandles, FALSE, 250);
        if (waitRes == WAIT_OBJECT_0 || waitRes == WAIT_FAILED) {
            break;
        }

        uint32_t maxStreamW = 1280u;
        uint32_t maxStreamH = 720u;
        uint32_t desiredHz = 60u;
        uint32_t maxHz = 60u;
        uint8_t desiredTopo = PNIB_TOPOLOGY_CLONE;
        {
            std::lock_guard<std::mutex> lk(monCtx->deviceCtx->configMutex);
            maxStreamW = monCtx->deviceCtx->streamMaxWidth;
            maxStreamH = monCtx->deviceCtx->streamMaxHeight;
            desiredHz = monCtx->deviceCtx->desiredRefreshHz;
            maxHz = monCtx->deviceCtx->maxRefreshHz;
            desiredTopo = monCtx->deviceCtx->desiredTopology;
        }
        const uint32_t effectiveHz = std::clamp<uint32_t>((std::min)(desiredHz, maxHz), 10u, 120u);
        const uint32_t usbCapHz = (std::min)(effectiveHz, 30u);
        const ULONGLONG minCaptureIntervalMs = std::max<ULONGLONG>(16ull, 1000ull / std::max<uint32_t>(1u, usbCapHz));

        // Pace before ReleaseAndAcquireBuffer so DWM coalesces 60Hz frames cleanly
        // without missing the final resting frame or holding a DWM buffer.
        if (waitRes == (WAIT_OBJECT_0 + 1) && lastCaptureMs != 0 &&
            monCtx->baselineSent.load(std::memory_order_acquire)) {
            const ULONGLONG elapsed = GetTickCount64() - lastCaptureMs;
            if (elapsed < minCaptureIntervalMs) {
                const DWORD paceWait = static_cast<DWORD>(minCaptureIntervalMs - elapsed);
                if (WaitForSingleObject(monCtx->stopEvent, paceWait) == WAIT_OBJECT_0) {
                    break;
                }
            }
        }

        IDARG_OUT_RELEASEANDACQUIREBUFFER acqOut{};
        HRESULT hr = IddCxSwapChainReleaseAndAcquireBuffer(monCtx->swapChain, &acqOut);
        if (hr == E_PENDING) {
            continue;
        }
        if (FAILED(hr)) {
            break;
        }

        ComPtr<IDXGIResource> surfaceRes;
        ComPtr<ID3D11Texture2D> frameTex;
        if (acqOut.MetaData.pSurface) {
            surfaceRes = acqOut.MetaData.pSurface;
            surfaceRes.As(&frameTex);
        }

        if (frameTex) {
            D3D11_TEXTURE2D_DESC texDesc{};
            frameTex->GetDesc(&texDesc);
            const bool needsDownscale = (texDesc.Width > maxStreamW || texDesc.Height > maxStreamH);
            uint32_t outW = texDesc.Width;
            uint32_t outH = texDesc.Height;
            if (needsDownscale && texDesc.Width > 0 && texDesc.Height > 0) {
                if (static_cast<uint64_t>(texDesc.Width) * maxStreamH >=
                    static_cast<uint64_t>(texDesc.Height) * maxStreamW) {
                    outW = maxStreamW;
                    outH = static_cast<uint32_t>(std::max<uint64_t>(
                        1ull,
                        (static_cast<uint64_t>(texDesc.Height) * maxStreamW) / texDesc.Width
                    ));
                } else {
                    outH = maxStreamH;
                    outW = static_cast<uint32_t>(std::max<uint64_t>(
                        1ull,
                        (static_cast<uint64_t>(texDesc.Width) * maxStreamH) / texDesc.Height
                    ));
                }
            }

            if (texDesc.Width > 0 && texDesc.Height > 0 &&
                texDesc.Width <= PNIB_MAX_FRAME_WIDTH && texDesc.Height <= PNIB_MAX_FRAME_HEIGHT) {

                bool usedGpuScale = false;
                if (needsDownscale) {
                    usedGpuScale = TryGpuDownscale(
                        monCtx,
                        frameTex.Get(),
                        texDesc.Width,
                        texDesc.Height,
                        outW,
                        outH
                    );
                }

                const uint32_t mapW = (needsDownscale && !usedGpuScale) ? texDesc.Width : outW;
                const uint32_t mapH = (needsDownscale && !usedGpuScale) ? texDesc.Height : outH;
                if (usedGpuScale || EnsureStagingTexture(monCtx, mapW, mapH)) {
                    if (!usedGpuScale) {
                        monCtx->d3dContext->CopyResource(monCtx->stagingTex.Get(), frameTex.Get());
                    }

                    D3D11_MAPPED_SUBRESOURCE mapped{};
                    if (SUCCEEDED(monCtx->d3dContext->Map(monCtx->stagingTex.Get(), 0, D3D11_MAP_READ, 0, &mapped))) {
                        const uint8_t* srcData = static_cast<const uint8_t*>(mapped.pData);
                        const size_t outBytes = static_cast<size_t>(outW) * outH * 4u;
                        stagingCopyBuf.resize(outBytes);
                        if (needsDownscale && !usedGpuScale) {
                            DownscaleBgraBilinearCached(
                                monCtx,
                                srcData,
                                mapped.RowPitch,
                                texDesc.Width,
                                texDesc.Height,
                                stagingCopyBuf.data(),
                                outW,
                                outH
                            );
                        } else {
                            const size_t rowBytes = static_cast<size_t>(outW) * 4u;
                            if (mapped.RowPitch == rowBytes) {
                                std::memcpy(stagingCopyBuf.data(), srcData, outBytes);
                            } else {
                                for (uint32_t row = 0; row < outH; ++row) {
                                    std::memcpy(
                                        stagingCopyBuf.data() + static_cast<size_t>(row) * rowBytes,
                                        srcData + static_cast<size_t>(row) * mapped.RowPitch,
                                        rowBytes
                                    );
                                }
                            }
                        }
                        monCtx->d3dContext->Unmap(monCtx->stagingTex.Get(), 0);

                        {
                            std::lock_guard<std::mutex> lk(monCtx->pendingMutex);
                            monCtx->pendingBgra.swap(stagingCopyBuf);
                            monCtx->pendingWidth = outW;
                            monCtx->pendingHeight = outH;
                            monCtx->pendingSrcWidth = texDesc.Width;
                            monCtx->pendingSrcHeight = texDesc.Height;
                            monCtx->pendingRefreshHz = usbCapHz;
                            monCtx->pendingReady = true;
                        }
                        lastCaptureMs = GetTickCount64();
                        if (monCtx->pendingFrameEvent) {
                            SetEvent(monCtx->pendingFrameEvent);
                        }
                    }
                }
            }
        }

        // Release DWM swapchain buffer immediately after fast copy; USB thread encodes & sends asynchronously.
        IddCxSwapChainFinishedProcessingFrame(monCtx->swapChain);
    }

    return 0;
}

} // namespace

} // namespace PineaUsbIdd

using namespace PineaUsbIdd;

extern "C" NTSTATUS DriverEntry(
    _In_ PDRIVER_OBJECT DriverObject,
    _In_ PUNICODE_STRING RegistryPath
) {
    WDF_DRIVER_CONFIG config;
    WDF_DRIVER_CONFIG_INIT(&config, PineaEvtDeviceAdd);
    return WdfDriverCreate(DriverObject, RegistryPath, WDF_NO_OBJECT_ATTRIBUTES, &config, WDF_NO_HANDLE);
}

extern "C" NTSTATUS PineaEvtDeviceAdd(
    _In_ WDFDRIVER Driver,
    _Inout_ PWDFDEVICE_INIT DeviceInit
) {
    UNREFERENCED_PARAMETER(Driver);

    WDF_PNPPOWER_EVENT_CALLBACKS pnpCallbacks;
    WDF_PNPPOWER_EVENT_CALLBACKS_INIT(&pnpCallbacks);
    pnpCallbacks.EvtDevicePrepareHardware = PineaEvtDevicePrepareHardware;
    pnpCallbacks.EvtDeviceReleaseHardware = PineaEvtDeviceReleaseHardware;
    pnpCallbacks.EvtDeviceD0Entry = PineaEvtDeviceD0Entry;
    pnpCallbacks.EvtDeviceD0Exit = PineaEvtDeviceD0Exit;
    WdfDeviceInitSetPnpPowerEventCallbacks(DeviceInit, &pnpCallbacks);

    IDD_CX_CLIENT_CONFIG iddConfig;
    IDD_CX_CLIENT_CONFIG_INIT(&iddConfig);
    iddConfig.EvtIddCxAdapterInitFinished = PineaEvtAdapterInitFinished;
    iddConfig.EvtIddCxAdapterCommitModes = PineaEvtAdapterCommitModes;
    iddConfig.EvtIddCxParseMonitorDescription = PineaEvtParseMonitorDescription;
    iddConfig.EvtIddCxMonitorGetDefaultDescriptionModes = PineaEvtMonitorGetDefaultDescriptionModes;
    iddConfig.EvtIddCxMonitorQueryTargetModes = PineaEvtMonitorQueryTargetModes;
    iddConfig.EvtIddCxMonitorAssignSwapChain = PineaEvtMonitorAssignSwapChain;
    iddConfig.EvtIddCxMonitorUnassignSwapChain = PineaEvtMonitorUnassignSwapChain;

    NTSTATUS status = IddCxDeviceInitConfig(DeviceInit, &iddConfig);
    LogTrace("DeviceAdd: IddCxDeviceInitConfig status=0x%08lx", static_cast<unsigned long>(status));
    if (!NT_SUCCESS(status)) {
        return status;
    }

    WDF_OBJECT_ATTRIBUTES deviceAttrs;
    WDF_OBJECT_ATTRIBUTES_INIT_CONTEXT_TYPE(&deviceAttrs, PineaDeviceContext);
    deviceAttrs.EvtCleanupCallback = PineaEvtDeviceCleanup;

    WDFDEVICE device = nullptr;
    status = WdfDeviceCreate(&DeviceInit, &deviceAttrs, &device);
    LogTrace("DeviceAdd: WdfDeviceCreate status=0x%08lx", static_cast<unsigned long>(status));
    if (!NT_SUCCESS(status)) {
        return status;
    }

    auto* devCtx = PineaGetDeviceContext(device);
    new (devCtx) DeviceContext();
    devCtx->wdfDevice = device;

    WDF_OBJECT_ATTRIBUTES lockAttrs;
    WDF_OBJECT_ATTRIBUTES_INIT(&lockAttrs);
    lockAttrs.ParentObject = device;
    status = WdfWaitLockCreate(&lockAttrs, &devCtx->usbLock);
    if (!NT_SUCCESS(status)) {
        return status;
    }

    status = IddCxDeviceInitialize(device);
    LogTrace("DeviceAdd: IddCxDeviceInitialize status=0x%08lx", static_cast<unsigned long>(status));
    return status;
}

extern "C" NTSTATUS PineaEvtDevicePrepareHardware(
    _In_ WDFDEVICE Device,
    _In_ WDFCMRESLIST ResourcesRaw,
    _In_ WDFCMRESLIST ResourcesTranslated
) {
    UNREFERENCED_PARAMETER(ResourcesRaw);
    UNREFERENCED_PARAMETER(ResourcesTranslated);

    auto* devCtx = PineaGetDeviceContext(Device);

    WDF_USB_DEVICE_CREATE_CONFIG usbConfig;
    WDF_USB_DEVICE_CREATE_CONFIG_INIT(&usbConfig, USBD_CLIENT_CONTRACT_VERSION_602);
    NTSTATUS status = WdfUsbTargetDeviceCreateWithParameters(Device, &usbConfig, WDF_NO_OBJECT_ATTRIBUTES, &devCtx->usbDevice);
    if (!NT_SUCCESS(status)) {
        return status;
    }

    WDF_USB_DEVICE_SELECT_CONFIG_PARAMS configParams;
    WDF_USB_DEVICE_SELECT_CONFIG_PARAMS_INIT_SINGLE_INTERFACE(&configParams);
    status = WdfUsbTargetDeviceSelectConfig(devCtx->usbDevice, WDF_NO_OBJECT_ATTRIBUTES, &configParams);
    if (!NT_SUCCESS(status)) {
        return status;
    }

    devCtx->usbInterface = configParams.Types.SingleInterface.ConfiguredUsbInterface;
    if (!devCtx->usbInterface) {
        return STATUS_DEVICE_CONFIGURATION_ERROR;
    }

    const UCHAR pipeCount = WdfUsbInterfaceGetNumConfiguredPipes(devCtx->usbInterface);
    for (UCHAR i = 0; i < pipeCount; ++i) {
        WDF_USB_PIPE_INFORMATION pipeInfo;
        WDF_USB_PIPE_INFORMATION_INIT(&pipeInfo);
        WDFUSBPIPE pipe = WdfUsbInterfaceGetConfiguredPipe(devCtx->usbInterface, i, &pipeInfo);
        if (pipeInfo.PipeType == WdfUsbPipeTypeBulk && WdfUsbTargetPipeIsOutEndpoint(pipe)) {
            devCtx->bulkOutPipe = pipe;
            break;
        }
    }
    if (!devCtx->bulkOutPipe) {
        return STATUS_DEVICE_CONFIGURATION_ERROR;
    }

    PnibDescriptor desc{};
    ULONG transferred = 0;
    status = SendVendorControl(
        devCtx,
        BmRequestDeviceToHost,
        PNIB_REQ_GET_DESCRIPTOR,
        0,
        &desc,
        sizeof(desc),
        &transferred
    );
    LogTrace(
        "PrepareHardware: GET_DESCRIPTOR status=0x%08lx bytes=%lu magic=0x%08x epoch=%u",
        static_cast<unsigned long>(status),
        transferred,
        desc.magic,
        desc.connection_epoch
    );
    if (NT_SUCCESS(status) && transferred == sizeof(desc) && desc.magic == PNIB_MAGIC_LE) {
        devCtx->remoteDescriptor = desc;
        if (desc.connection_epoch > 0) {
            devCtx->connectionEpoch.store(desc.connection_epoch + 1u, std::memory_order_release);
        }
    }

    PnibDisplayConfig cfg{};
    if (NT_SUCCESS(QueryRemoteConfig(devCtx, cfg))) {
        ApplyRemoteDisplayConfig(devCtx, cfg, false, false);
        LogTrace(
            "PrepareHardware: GET_CONFIG %ux%u@%uHz stream_max=%ux%u@%uHz topo=%u seq=%u",
            cfg.desired_width,
            cfg.desired_height,
            cfg.desired_refresh_hz,
            cfg.stream_max_width,
            cfg.stream_max_height,
            cfg.max_refresh_hz,
            static_cast<unsigned>(cfg.desired_topology),
            static_cast<unsigned>(cfg.config_seq)
        );
    }

    devCtx->usbReady.store(true, std::memory_order_release);
    return STATUS_SUCCESS;
}

extern "C" NTSTATUS PineaEvtDeviceReleaseHardware(
    _In_ WDFDEVICE Device,
    _In_ WDFCMRESLIST ResourcesTranslated
) {
    UNREFERENCED_PARAMETER(ResourcesTranslated);
    auto* devCtx = PineaGetDeviceContext(Device);
    devCtx->usbReady.store(false, std::memory_order_release);
    StopControlPollThread(devCtx);
    devCtx->bulkOutPipe = nullptr;
    devCtx->usbInterface = nullptr;
    devCtx->usbDevice = nullptr;
    return STATUS_SUCCESS;
}

extern "C" NTSTATUS PineaEvtDeviceD0Entry(
    _In_ WDFDEVICE Device,
    _In_ WDF_POWER_DEVICE_STATE PreviousState
) {
    UNREFERENCED_PARAMETER(PreviousState);
    auto* devCtx = PineaGetDeviceContext(Device);
    devCtx->connectionEpoch.fetch_add(1u, std::memory_order_acq_rel);
    devCtx->usbReady.store(devCtx->bulkOutPipe != nullptr, std::memory_order_release);

    if (!devCtx->iddAdapter) {
        IDDCX_ENDPOINT_VERSION hwVer{};
        hwVer.Size = sizeof(hwVer);
        hwVer.MajorVer = 1;
        hwVer.MinorVer = 0;
        hwVer.Build = 1;

        IDDCX_ENDPOINT_VERSION fwVer{};
        fwVer.Size = sizeof(fwVer);
        fwVer.MajorVer = 1;
        fwVer.MinorVer = 0;
        fwVer.Build = 1;

        IDDCX_ADAPTER_CAPS caps{};
        caps.Size = sizeof(caps);
        caps.Flags = IDDCX_ADAPTER_FLAGS_NONE;
        caps.MaxMonitorsSupported = 1;
        caps.MaxDisplayPipelineRate = 1920ull * 1080ull * 60ull * 2ull;
        caps.StaticDesktopReencodeFrameCount = 0;
        caps.EndPointDiagnostics.Size = sizeof(caps.EndPointDiagnostics);
        caps.EndPointDiagnostics.GammaSupport = IDDCX_FEATURE_IMPLEMENTATION_NONE;
        caps.EndPointDiagnostics.TransmissionType = IDDCX_TRANSMISSION_TYPE_WIRED_USB;
        caps.EndPointDiagnostics.pEndPointFriendlyName = L"PineaCAM USB Display";
        caps.EndPointDiagnostics.pEndPointModelName = L"PineaCAM USB Bulk Display";
        caps.EndPointDiagnostics.pEndPointManufacturerName = L"PineaCAM";
        caps.EndPointDiagnostics.pHardwareVersion = &hwVer;
        caps.EndPointDiagnostics.pFirmwareVersion = &fwVer;

        WDF_OBJECT_ATTRIBUTES adapterAttrs;
        WDF_OBJECT_ATTRIBUTES_INIT_CONTEXT_TYPE(&adapterAttrs, PineaAdapterContext);

        IDARG_IN_ADAPTER_INIT adapterInit{};
        adapterInit.WdfDevice = Device;
        adapterInit.pCaps = &caps;
        adapterInit.ObjectAttributes = &adapterAttrs;

        IDARG_OUT_ADAPTER_INIT adapterOut{};
        const NTSTATUS status = IddCxAdapterInitAsync(&adapterInit, &adapterOut);
        LogTrace("D0Entry: IddCxAdapterInitAsync status=0x%08lx", static_cast<unsigned long>(status));
        if (!NT_SUCCESS(status)) {
            return status;
        }
        devCtx->iddAdapter = adapterOut.AdapterObject;
        auto* adapterCtx = PineaGetAdapterContext(adapterOut.AdapterObject);
        adapterCtx->deviceCtx = devCtx;
    } else if (devCtx->iddMonitor && devCtx->monitorArrived.load(std::memory_order_acquire)) {
        StartControlPollThread(devCtx);
    }
    return STATUS_SUCCESS;
}

extern "C" NTSTATUS PineaEvtDeviceD0Exit(
    _In_ WDFDEVICE Device,
    _In_ WDF_POWER_DEVICE_STATE TargetState
) {
    UNREFERENCED_PARAMETER(TargetState);
    auto* devCtx = PineaGetDeviceContext(Device);
    devCtx->usbReady.store(false, std::memory_order_release);
    StopControlPollThread(devCtx);
    return STATUS_SUCCESS;
}

extern "C" VOID PineaEvtDeviceCleanup(
    _In_ WDFOBJECT Object
) {
    auto* devCtx = PineaGetDeviceContext(static_cast<WDFDEVICE>(Object));
    if (devCtx) {
        devCtx->usbReady.store(false, std::memory_order_release);
        StopControlPollThread(devCtx);
        devCtx->~DeviceContext();
    }
}

extern "C" VOID PineaEvtMonitorCleanup(
    _In_ WDFOBJECT Object
) {
    auto* monCtx = PineaGetMonitorContext(static_cast<IDDCX_MONITOR>(Object));
    if (monCtx) {
        monCtx->~MonitorContext();
    }
}

extern "C" NTSTATUS PineaEvtAdapterInitFinished(
    _In_ IDDCX_ADAPTER AdapterObject,
    _In_ const IDARG_IN_ADAPTER_INIT_FINISHED* pInArgs
) {
    LogTrace("AdapterInitFinished: AdapterInitStatus=0x%08lx", static_cast<unsigned long>(pInArgs->AdapterInitStatus));
    if (!NT_SUCCESS(pInArgs->AdapterInitStatus)) {
        return pInArgs->AdapterInitStatus;
    }

    auto* adapterCtx = PineaGetAdapterContext(AdapterObject);
    auto* devCtx = adapterCtx ? adapterCtx->deviceCtx : nullptr;
    if (!devCtx) {
        return STATUS_INVALID_PARAMETER;
    }

    uint32_t prefW = 1920u;
    uint32_t prefH = 1080u;
    uint32_t prefHz = 60u;
    {
        std::lock_guard<std::mutex> lk(devCtx->configMutex);
        prefW = devCtx->desiredWidth;
        prefH = devCtx->desiredHeight;
        prefHz = devCtx->desiredRefreshHz;
    }

    uint8_t edid[128]{};
    BuildEdidCopy(edid, prefW, prefH, prefHz);

    static constexpr GUID kMonitorContainerId = {
        0x7a4e3d21u, 0x9b54u, 0x4c1au, {0x8fu, 0x12u, 0x34u, 0x56u, 0x78u, 0x9au, 0xbcu, 0xdeu}
    };

    IDDCX_MONITOR_INFO monInfo{};
    monInfo.Size = sizeof(monInfo);
    monInfo.MonitorType = DISPLAYCONFIG_OUTPUT_TECHNOLOGY_INDIRECT_WIRED;
    monInfo.ConnectorIndex = 0;
    monInfo.MonitorDescription.Size = sizeof(monInfo.MonitorDescription);
    monInfo.MonitorDescription.Type = IDDCX_MONITOR_DESCRIPTION_TYPE_EDID;
    monInfo.MonitorDescription.DataSize = sizeof(edid);
    monInfo.MonitorDescription.pData = edid;
    monInfo.MonitorContainerId = kMonitorContainerId;

    WDF_OBJECT_ATTRIBUTES monAttrs;
    WDF_OBJECT_ATTRIBUTES_INIT_CONTEXT_TYPE(&monAttrs, PineaMonitorContext);
    monAttrs.EvtCleanupCallback = PineaEvtMonitorCleanup;

    IDARG_IN_MONITORCREATE createIn{};
    createIn.ObjectAttributes = &monAttrs;
    createIn.pMonitorInfo = &monInfo;

    IDARG_OUT_MONITORCREATE createOut{};
    NTSTATUS status = IddCxMonitorCreate(AdapterObject, &createIn, &createOut);
    LogTrace("AdapterInitFinished: IddCxMonitorCreate status=0x%08lx", static_cast<unsigned long>(status));
    if (!NT_SUCCESS(status)) {
        return status;
    }

    auto* monCtx = PineaGetMonitorContext(createOut.MonitorObject);
    new (monCtx) MonitorContext();
    monCtx->deviceCtx = devCtx;
    monCtx->iddMonitor = createOut.MonitorObject;
    devCtx->iddMonitor = createOut.MonitorObject;

    IDARG_OUT_MONITORARRIVAL arrivalOut{};
    status = IddCxMonitorArrival(createOut.MonitorObject, &arrivalOut);
    LogTrace(
        "AdapterInitFinished: IddCxMonitorArrival status=0x%08lx targetId=%u",
        static_cast<unsigned long>(status),
        arrivalOut.OsTargetId
    );
    if (NT_SUCCESS(status)) {
        devCtx->monitorArrived.store(true, std::memory_order_release);
        PnibDisplayConfig cfg{};
        if (NT_SUCCESS(QueryRemoteConfig(devCtx, cfg))) {
            ApplyRemoteDisplayConfig(devCtx, cfg, false, true);
        }
        StartControlPollThread(devCtx);
    }
    return status;
}

extern "C" NTSTATUS PineaEvtAdapterCommitModes(
    _In_ IDDCX_ADAPTER AdapterObject,
    _In_ const IDARG_IN_COMMITMODES* pInArgs
) {
    auto* adapterCtx = PineaGetAdapterContext(AdapterObject);
    auto* devCtx = adapterCtx ? adapterCtx->deviceCtx : nullptr;
    if (devCtx && devCtx->iddMonitor && pInArgs && pInArgs->PathCount > 0 && pInArgs->pPaths) {
        auto* monCtx = PineaGetMonitorContext(devCtx->iddMonitor);
        for (UINT i = 0; i < pInArgs->PathCount; ++i) {
            const auto& path = pInArgs->pPaths[i];
            if (path.MonitorObject == devCtx->iddMonitor && (path.Flags & IDDCX_PATH_FLAGS_ACTIVE) != 0) {
                const auto& sig = path.TargetVideoSignalInfo;
                if (sig.activeSize.cx > 0 && sig.activeSize.cy > 0) {
                    monCtx->activeWidth = static_cast<uint32_t>(sig.activeSize.cx);
                    monCtx->activeHeight = static_cast<uint32_t>(sig.activeSize.cy);
                    if (sig.vSyncFreq.Denominator > 0 && sig.vSyncFreq.Numerator > 0) {
                        monCtx->activeRefreshHz = static_cast<uint32_t>(sig.vSyncFreq.Numerator / sig.vSyncFreq.Denominator);
                    }
                    LogTrace(
                        "CommitModes: active=%ux%u@%uHz",
                        monCtx->activeWidth,
                        monCtx->activeHeight,
                        monCtx->activeRefreshHz
                    );
                }
                break;
            }
        }
    }
    return STATUS_SUCCESS;
}

extern "C" NTSTATUS PineaEvtParseMonitorDescription(
    _In_ const IDARG_IN_PARSEMONITORDESCRIPTION* pInArgs,
    _Out_ IDARG_OUT_PARSEMONITORDESCRIPTION* pOutArgs
) {
    const auto modes = ParseEdidModes(
        static_cast<const uint8_t*>(pInArgs->MonitorDescription.pData),
        pInArgs->MonitorDescription.DataSize
    );
    pOutArgs->MonitorModeBufferOutputCount = static_cast<UINT>(modes.size());
    if (pInArgs->MonitorModeBufferInputCount < modes.size()) {
        return pInArgs->MonitorModeBufferInputCount == 0 ? STATUS_SUCCESS : STATUS_BUFFER_TOO_SMALL;
    }

    for (size_t i = 0; i < modes.size(); ++i) {
        auto& dst = pInArgs->pMonitorModes[i];
        RtlZeroMemory(&dst, sizeof(dst));
        dst.Size = sizeof(dst);
        dst.Origin = IDDCX_MONITOR_MODE_ORIGIN_MONITORDESCRIPTOR;
        FillSignalInfo(
            dst.MonitorVideoSignalInfo,
            modes[i].width,
            modes[i].height,
            modes[i].refreshHz,
            false
        );
    }
    pOutArgs->PreferredMonitorModeIdx = 0;
    return STATUS_SUCCESS;
}

extern "C" NTSTATUS PineaEvtMonitorGetDefaultDescriptionModes(
    _In_ IDDCX_MONITOR MonitorObject,
    _In_ const IDARG_IN_GETDEFAULTDESCRIPTIONMODES* pInArgs,
    _Out_ IDARG_OUT_GETDEFAULTDESCRIPTIONMODES* pOutArgs
) {
    auto* monCtx = PineaGetMonitorContext(MonitorObject);
    const DeviceContext* devCtx = monCtx ? monCtx->deviceCtx : nullptr;
    const auto modes = BuildPrioritizedModes(devCtx);
    pOutArgs->DefaultMonitorModeBufferOutputCount = static_cast<UINT>(modes.size());
    if (pInArgs->DefaultMonitorModeBufferInputCount < modes.size()) {
        return pInArgs->DefaultMonitorModeBufferInputCount == 0 ? STATUS_SUCCESS : STATUS_BUFFER_TOO_SMALL;
    }

    for (size_t i = 0; i < modes.size(); ++i) {
        auto& dst = pInArgs->pDefaultMonitorModes[i];
        RtlZeroMemory(&dst, sizeof(dst));
        dst.Size = sizeof(dst);
        dst.Origin = IDDCX_MONITOR_MODE_ORIGIN_DRIVER;
        FillSignalInfo(
            dst.MonitorVideoSignalInfo,
            modes[i].width,
            modes[i].height,
            modes[i].refreshHz,
            false
        );
    }
    pOutArgs->PreferredMonitorModeIdx = 0;
    return STATUS_SUCCESS;
}

extern "C" NTSTATUS PineaEvtMonitorQueryTargetModes(
    _In_ IDDCX_MONITOR MonitorObject,
    _In_ const IDARG_IN_QUERYTARGETMODES* pInArgs,
    _Out_ IDARG_OUT_QUERYTARGETMODES* pOutArgs
) {
    auto* monCtx = PineaGetMonitorContext(MonitorObject);
    const DeviceContext* devCtx = monCtx ? monCtx->deviceCtx : nullptr;
    const auto modes = BuildPrioritizedModes(devCtx);
    pOutArgs->TargetModeBufferOutputCount = static_cast<UINT>(modes.size());
    if (pInArgs->TargetModeBufferInputCount < modes.size()) {
        return pInArgs->TargetModeBufferInputCount == 0 ? STATUS_SUCCESS : STATUS_BUFFER_TOO_SMALL;
    }

    for (size_t i = 0; i < modes.size(); ++i) {
        auto& dst = pInArgs->pTargetModes[i];
        RtlZeroMemory(&dst, sizeof(dst));
        dst.Size = sizeof(dst);
        FillSignalInfo(
            dst.TargetVideoSignalInfo.targetVideoSignalInfo,
            modes[i].width,
            modes[i].height,
            modes[i].refreshHz,
            true
        );
        dst.RequiredBandwidth = dst.TargetVideoSignalInfo.targetVideoSignalInfo.pixelRate;
    }
    return STATUS_SUCCESS;
}

extern "C" NTSTATUS PineaEvtMonitorAssignSwapChain(
    _In_ IDDCX_MONITOR MonitorObject,
    _In_ const IDARG_IN_SETSWAPCHAIN* pInArgs
) {
    auto* monCtx = PineaGetMonitorContext(MonitorObject);
    if (!monCtx || !monCtx->deviceCtx) {
        return STATUS_INVALID_PARAMETER;
    }

    PineaEvtMonitorUnassignSwapChain(MonitorObject);

    monCtx->swapChain = pInArgs->hSwapChain;
    monCtx->newFrameEvent = pInArgs->hNextSurfaceAvailable;
    monCtx->renderAdapterLuid = pInArgs->RenderAdapterLuid;
    monCtx->stopEvent = CreateEventW(nullptr, TRUE, FALSE, nullptr);
    monCtx->pendingFrameEvent = CreateEventW(nullptr, FALSE, FALSE, nullptr);
    if (!monCtx->stopEvent || !monCtx->pendingFrameEvent) {
        if (monCtx->pendingFrameEvent) {
            CloseHandle(monCtx->pendingFrameEvent);
            monCtx->pendingFrameEvent = nullptr;
        }
        if (monCtx->stopEvent) {
            CloseHandle(monCtx->stopEvent);
            monCtx->stopEvent = nullptr;
        }
        monCtx->swapChain = nullptr;
        return STATUS_INSUFFICIENT_RESOURCES;
    }

    uint32_t maxStreamW = 1280u;
    uint32_t maxStreamH = 720u;
    uint32_t desiredHz = 60u;
    uint32_t maxHz = 60u;
    uint8_t desiredTopo = PNIB_TOPOLOGY_CLONE;
    {
        std::lock_guard<std::mutex> lk(monCtx->deviceCtx->configMutex);
        maxStreamW = monCtx->deviceCtx->streamMaxWidth;
        maxStreamH = monCtx->deviceCtx->streamMaxHeight;
        desiredHz = monCtx->deviceCtx->desiredRefreshHz;
        maxHz = monCtx->deviceCtx->maxRefreshHz;
        desiredTopo = monCtx->deviceCtx->desiredTopology;
    }
    const uint32_t effHz = std::clamp<uint32_t>((std::min)(desiredHz, maxHz), 10u, 120u);
    const uint32_t usbCapHz = (desiredTopo == PNIB_TOPOLOGY_EXTEND)
        ? (std::min)(effHz, 20u)
        : (std::min)(effHz, 15u);

    const uint32_t nextEpoch = monCtx->deviceCtx->connectionEpoch.fetch_add(1u, std::memory_order_acq_rel) + 1u;
    uint32_t wireW = monCtx->activeWidth;
    uint32_t wireH = monCtx->activeHeight;
    if (wireW > maxStreamW || wireH > maxStreamH) {
        if (static_cast<uint64_t>(wireW) * maxStreamH >= static_cast<uint64_t>(wireH) * maxStreamW) {
            wireH = static_cast<uint32_t>(std::max<uint64_t>(1ull, (static_cast<uint64_t>(wireH) * maxStreamW) / wireW));
            wireW = maxStreamW;
        } else {
            wireW = static_cast<uint32_t>(std::max<uint64_t>(1ull, (static_cast<uint64_t>(wireW) * maxStreamH) / wireH));
            wireH = maxStreamH;
        }
    }
    monCtx->frameSeq = 0;
    monCtx->baselineSent.store(false, std::memory_order_release);
    monCtx->lastWireWidth = wireW;
    monCtx->lastWireHeight = wireH;
    {
        std::lock_guard<std::mutex> lk(monCtx->pendingMutex);
        monCtx->pendingReady = false;
    }

    PnibSetModeReq modeReq{};
    modeReq.width = static_cast<uint16_t>(wireW);
    modeReq.height = static_cast<uint16_t>(wireH);
    modeReq.refresh_hz = static_cast<uint16_t>(usbCapHz);
    modeReq.pixel_format_flags = PNIB_FLAG_RGB565;
    modeReq.connection_epoch = nextEpoch;
    const NTSTATUS modeStatus = SendVendorControl(
        monCtx->deviceCtx,
        BmRequestHostToDevice,
        PNIB_REQ_SET_MODE,
        0,
        &modeReq,
        sizeof(modeReq)
    );
    LogTrace(
        "AssignSwapChain: SET_MODE active=%ux%u -> wire=%ux%u@%uHz epoch=%u status=0x%08lx",
        monCtx->activeWidth,
        monCtx->activeHeight,
        modeReq.width,
        modeReq.height,
        modeReq.refresh_hz,
        modeReq.connection_epoch,
        static_cast<unsigned long>(modeStatus)
    );

    monCtx->usbSendThread = CreateThread(nullptr, 0, UsbSendThreadProc, monCtx, 0, nullptr);
    monCtx->workerThread = CreateThread(nullptr, 0, SwapChainThreadProc, monCtx, 0, nullptr);
    if (!monCtx->usbSendThread || !monCtx->workerThread) {
        PineaEvtMonitorUnassignSwapChain(MonitorObject);
        return STATUS_INSUFFICIENT_RESOURCES;
    }
    return STATUS_SUCCESS;
}

extern "C" NTSTATUS PineaEvtMonitorUnassignSwapChain(
    _In_ IDDCX_MONITOR MonitorObject
) {
    auto* monCtx = PineaGetMonitorContext(MonitorObject);
    if (!monCtx) {
        return STATUS_SUCCESS;
    }

    if (monCtx->stopEvent) {
        SetEvent(monCtx->stopEvent);
    }
    if (monCtx->workerThread) {
        WaitForSingleObject(monCtx->workerThread, INFINITE);
        CloseHandle(monCtx->workerThread);
        monCtx->workerThread = nullptr;
    }
    if (monCtx->usbSendThread) {
        WaitForSingleObject(monCtx->usbSendThread, INFINITE);
        CloseHandle(monCtx->usbSendThread);
        monCtx->usbSendThread = nullptr;
    }
    if (monCtx->pendingFrameEvent) {
        CloseHandle(monCtx->pendingFrameEvent);
        monCtx->pendingFrameEvent = nullptr;
    }
    if (monCtx->stopEvent) {
        CloseHandle(monCtx->stopEvent);
        monCtx->stopEvent = nullptr;
    }
    if (monCtx->swapChain) {
        WdfObjectDelete(monCtx->swapChain);
        monCtx->swapChain = nullptr;
    }
    {
        std::lock_guard<std::mutex> lk(monCtx->pendingMutex);
        monCtx->pendingBgra.clear();
        monCtx->pendingReady = false;
    }
    monCtx->vpEnum.Reset();
    monCtx->videoProc.Reset();
    monCtx->gpuSrcTex.Reset();
    monCtx->gpuScaledTex.Reset();
    monCtx->videoContext.Reset();
    monCtx->videoDevice.Reset();
    monCtx->stagingTex.Reset();
    monCtx->stagingWidth = 0;
    monCtx->stagingHeight = 0;
    monCtx->vpSrcWidth = 0;
    monCtx->vpSrcHeight = 0;
    monCtx->vpDstWidth = 0;
    monCtx->vpDstHeight = 0;
    monCtx->gpuScalerFailed = false;
    monCtx->baselineSent.store(false, std::memory_order_release);
    monCtx->hasValidFrame = false;
    monCtx->outWidth = 0;
    monCtx->outHeight = 0;
    monCtx->lastWireWidth = 0;
    monCtx->lastWireHeight = 0;
    monCtx->newFrameEvent = nullptr;
    return STATUS_SUCCESS;
}
