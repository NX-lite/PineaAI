#include <os/log.h>
#include <string.h>

#include <DriverKit/IOLib.h>
#include <DriverKit/IOBufferMemoryDescriptor.h>
#include <DriverKit/IOMemoryMap.h>
#include <USBDriverKit/AppleUSBDefinitions.h>
#include <USBDriverKit/IOUSBHostDevice.h>
#include <USBDriverKit/IOUSBHostInterface.h>
#include <USBDriverKit/IOUSBHostPipe.h>

#include "PineaUsbDisplayDriver.h"
#include "protocol.h"

namespace {

constexpr uint64_t kUserClientSelectorSetMode     = 0;
constexpr uint64_t kUserClientSelectorSubmitFrame = 1;
constexpr uint64_t kUserClientSelectorResync      = 2;

struct UserClientFrameParams {
    uint16_t x;
    uint16_t y;
    uint16_t w;
    uint16_t h;
    uint16_t display_w;
    uint16_t display_h;
    uint32_t row_stride;
    uint32_t flags;
};

struct UserClientModeParams {
    uint16_t width;
    uint16_t height;
    uint16_t refresh_hz;
    uint16_t format_flags;
};

inline void EncodeBgraRectToRgb565(
    const uint8_t * bgraBase,
    uint32_t rowStride,
    uint16_t w,
    uint16_t h,
    uint8_t * dstRgb565
) {
    size_t outIdx = 0;
    for (uint16_t row = 0; row < h; ++row) {
        const uint8_t * srcRow = bgraBase + static_cast<size_t>(row) * rowStride;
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

} // namespace

struct PineaUsbDisplayDriver_IVars {
    IOUSBHostInterface * usbInterface = nullptr;
    IOUSBHostPipe * bulkOutPipe = nullptr;
    OSAction * bulkCompletionAction = nullptr;
    IOBufferMemoryDescriptor * transferBuffer = nullptr;
    IOMemoryMap * transferMap = nullptr;
    uint64_t transferCapacity = 0;

    uint16_t interfaceNumber = PNIB_USB_INTERFACE_INDEX;
    uint32_t connectionEpoch = 1;
    uint32_t frameSeq = 0;
    uint16_t displayWidth = 1280;
    uint16_t displayHeight = 720;
    bool baselineSent = false;
    bool ioInFlight = false;
};

bool PineaUsbDisplayDriver::init() {
    if (!super::init()) {
        return false;
    }
    ivars = IONewZero(PineaUsbDisplayDriver_IVars, 1);
    return ivars != nullptr;
}

void PineaUsbDisplayDriver::free() {
    if (ivars) {
        OSSafeReleaseNULL(ivars->transferMap);
        OSSafeReleaseNULL(ivars->transferBuffer);
        OSSafeReleaseNULL(ivars->bulkCompletionAction);
        OSSafeReleaseNULL(ivars->bulkOutPipe);
        OSSafeReleaseNULL(ivars->usbInterface);
        IOSafeDeleteNULL(ivars, PineaUsbDisplayDriver_IVars, 1);
    }
    super::free();
}

kern_return_t IMPL(PineaUsbDisplayDriver, Start) {
    kern_return_t ret = Start(provider, SUPERDISPATCH);
    if (ret != kIOReturnSuccess) {
        return ret;
    }

    ivars->usbInterface = OSDynamicCast(IOUSBHostInterface, provider);
    if (!ivars->usbInterface) {
        os_log(OS_LOG_DEFAULT, "PineaUsbDisplayDriver: provider is not IOUSBHostInterface");
        Stop(provider, SUPERDISPATCH);
        return kIOReturnUnsupported;
    }
    ivars->usbInterface->retain();

    ret = ivars->usbInterface->Open(this, 0, nullptr);
    if (ret != kIOReturnSuccess) {
        os_log(OS_LOG_DEFAULT, "PineaUsbDisplayDriver: Open failed: 0x%x", ret);
        Stop(provider, SUPERDISPATCH);
        return ret;
    }

    const IOUSBConfigurationDescriptor * cfgDesc = ivars->usbInterface->CopyConfigurationDescriptor();
    const IOUSBInterfaceDescriptor * intfDesc = cfgDesc
        ? ivars->usbInterface->GetInterfaceDescriptor(cfgDesc)
        : nullptr;
    if (!intfDesc) {
        if (cfgDesc) {
            IOUSBHostFreeDescriptor(cfgDesc);
        }
        Stop(provider, SUPERDISPATCH);
        return kIOReturnNotFound;
    }
    ivars->interfaceNumber = intfDesc->bInterfaceNumber;

    // Locate the single Bulk OUT endpoint on ffs.gud (MI_03).
    const IOUSBEndpointDescriptor * epDesc = nullptr;
    while ((epDesc = IOUSBGetNextEndpointDescriptor(cfgDesc, intfDesc, reinterpret_cast<const IOUSBDescriptorHeader *>(epDesc))) != nullptr) {
        const uint8_t epType = epDesc->bmAttributes & kIOUSBEndpointDescriptorTransferTypeMask;
        const bool isOut = (epDesc->bEndpointAddress & kIOUSBEndpointDescriptorDirectionMask) == kIOUSBEndpointDescriptorDirectionOut;
        if (epType == kIOUSBEndpointDescriptorTransferTypeBulk && isOut) {
            ret = ivars->usbInterface->CopyPipe(epDesc->bEndpointAddress, &ivars->bulkOutPipe);
            if (ret == kIOReturnSuccess && ivars->bulkOutPipe) {
                break;
            }
        }
    }
    IOUSBHostFreeDescriptor(cfgDesc);

    if (!ivars->bulkOutPipe) {
        os_log(OS_LOG_DEFAULT, "PineaUsbDisplayDriver: Bulk OUT pipe not found on interface %u", ivars->interfaceNumber);
        Stop(provider, SUPERDISPATCH);
        return kIOReturnNotFound;
    }

    ret = CreateActionCompleteBulkOut(sizeof(void *), &ivars->bulkCompletionAction);
    if (ret != kIOReturnSuccess) {
        Stop(provider, SUPERDISPATCH);
        return ret;
    }

    // Probe device PNIB descriptor via EP0 Vendor Control IN (0xC1, PNIB_REQ_GET_DESCRIPTOR).
    IOBufferMemoryDescriptor * descBuf = nullptr;
    ret = IOBufferMemoryDescriptor::Create(kIOMemoryDirectionIn, sizeof(PnibDescriptor), 0, &descBuf);
    if (ret == kIOReturnSuccess && descBuf) {
        uint16_t bytesTransferred = 0;
        const uint8_t bmReqType =
            kIOUSBDeviceRequestDirectionIn | kIOUSBDeviceRequestTypeVendor | kIOUSBDeviceRequestRecipientInterface;
        kern_return_t ctrlRet = ivars->usbInterface->DeviceRequest(
            this,
            bmReqType,
            PNIB_REQ_GET_DESCRIPTOR,
            0,
            ivars->interfaceNumber,
            sizeof(PnibDescriptor),
            descBuf,
            &bytesTransferred,
            1000
        );
        if (ctrlRet == kIOReturnSuccess && bytesTransferred == sizeof(PnibDescriptor)) {
            IOMemoryMap * map = nullptr;
            if (descBuf->CreateMapping(0, 0, 0, 0, 0, &map) == kIOReturnSuccess && map) {
                const auto * remoteDesc = reinterpret_cast<const PnibDescriptor *>(map->GetAddress());
                if (remoteDesc->magic == PNIB_MAGIC_LE) {
                    ivars->connectionEpoch = remoteDesc->connection_epoch + 1u;
                    if (remoteDesc->preferred_width > 0 && remoteDesc->preferred_height > 0) {
                        ivars->displayWidth = remoteDesc->preferred_width;
                        ivars->displayHeight = remoteDesc->preferred_height;
                    }
                }
                OSSafeReleaseNULL(map);
            }
        }
        OSSafeReleaseNULL(descBuf);
    }

    // Allocate reusable DMA buffer for [PnibFrameHeader + RGB565 payload].
    const uint64_t initialCap = sizeof(PnibFrameHeader) + (1920ull * 1080ull * 2ull);
    ret = IOBufferMemoryDescriptor::Create(kIOMemoryDirectionOut, initialCap, 0, &ivars->transferBuffer);
    if (ret != kIOReturnSuccess || !ivars->transferBuffer) {
        Stop(provider, SUPERDISPATCH);
        return ret;
    }
    ret = ivars->transferBuffer->CreateMapping(0, 0, 0, 0, 0, &ivars->transferMap);
    if (ret != kIOReturnSuccess || !ivars->transferMap) {
        Stop(provider, SUPERDISPATCH);
        return ret;
    }
    ivars->transferCapacity = initialCap;
    ivars->baselineSent = false;

    ret = RegisterService();
    if (ret != kIOReturnSuccess) {
        Stop(provider, SUPERDISPATCH);
        return ret;
    }
    return kIOReturnSuccess;
}

kern_return_t IMPL(PineaUsbDisplayDriver, Stop) {
    if (ivars->bulkOutPipe) {
        ivars->bulkOutPipe->Abort(kIOUSBHostAbortOptionSynchronous, kIOReturnAborted, this);
    }
    if (ivars->usbInterface) {
        ivars->usbInterface->Close(this, 0);
    }
    ivars->baselineSent = false;
    ivars->ioInFlight = false;
    return Stop(provider, SUPERDISPATCH);
}

kern_return_t PineaUsbDisplayDriver::SetDisplayMode(
    uint16_t width,
    uint16_t height,
    uint16_t refreshHz,
    uint16_t formatFlags
) {
    if (!ivars || !ivars->usbInterface || width == 0 || height == 0 ||
        width > PNIB_MAX_FRAME_WIDTH || height > PNIB_MAX_FRAME_HEIGHT) {
        return kIOReturnBadArgument;
    }

    ivars->displayWidth = width;
    ivars->displayHeight = height;
    ivars->connectionEpoch += 1u;
    ivars->frameSeq = 0;
    ivars->baselineSent = false;

    IOBufferMemoryDescriptor * reqBuf = nullptr;
    kern_return_t ret = IOBufferMemoryDescriptor::Create(kIOMemoryDirectionOut, sizeof(PnibSetModeReq), 0, &reqBuf);
    if (ret != kIOReturnSuccess || !reqBuf) {
        return ret;
    }

    IOMemoryMap * map = nullptr;
    ret = reqBuf->CreateMapping(0, 0, 0, 0, 0, &map);
    if (ret == kIOReturnSuccess && map) {
        auto * modeReq = reinterpret_cast<PnibSetModeReq *>(map->GetAddress());
        modeReq->width = width;
        modeReq->height = height;
        modeReq->refresh_hz = refreshHz ? refreshHz : 60u;
        modeReq->pixel_format_flags = formatFlags ? formatFlags : PNIB_FLAG_RGB565;
        modeReq->connection_epoch = ivars->connectionEpoch;

        uint16_t transferred = 0;
        const uint8_t bmReqType =
            kIOUSBDeviceRequestDirectionOut | kIOUSBDeviceRequestTypeVendor | kIOUSBDeviceRequestRecipientInterface;
        ret = ivars->usbInterface->DeviceRequest(
            this,
            bmReqType,
            PNIB_REQ_SET_MODE,
            0,
            ivars->interfaceNumber,
            sizeof(PnibSetModeReq),
            reqBuf,
            &transferred,
            1000
        );
        OSSafeReleaseNULL(map);
    }
    OSSafeReleaseNULL(reqBuf);
    return ret;
}

kern_return_t PineaUsbDisplayDriver::ResyncEndpoint() {
    if (!ivars || !ivars->usbInterface || !ivars->bulkOutPipe) {
        return kIOReturnNotReady;
    }
    ivars->bulkOutPipe->ClearStall(true);
    ivars->connectionEpoch += 1u;
    ivars->frameSeq = 0;
    ivars->baselineSent = false;

    IOBufferMemoryDescriptor * epochBuf = nullptr;
    kern_return_t ret = IOBufferMemoryDescriptor::Create(kIOMemoryDirectionOut, sizeof(uint32_t), 0, &epochBuf);
    if (ret != kIOReturnSuccess || !epochBuf) {
        return ret;
    }

    IOMemoryMap * map = nullptr;
    ret = epochBuf->CreateMapping(0, 0, 0, 0, 0, &map);
    if (ret == kIOReturnSuccess && map) {
        *reinterpret_cast<uint32_t *>(map->GetAddress()) = ivars->connectionEpoch;
        uint16_t transferred = 0;
        const uint8_t bmReqType =
            kIOUSBDeviceRequestDirectionOut | kIOUSBDeviceRequestTypeVendor | kIOUSBDeviceRequestRecipientInterface;
        ret = ivars->usbInterface->DeviceRequest(
            this,
            bmReqType,
            PNIB_REQ_RESYNC,
            0,
            ivars->interfaceNumber,
            sizeof(uint32_t),
            epochBuf,
            &transferred,
            1000
        );
        OSSafeReleaseNULL(map);
    }
    OSSafeReleaseNULL(epochBuf);
    return ret;
}

kern_return_t PineaUsbDisplayDriver::SubmitVirtualDisplayRect(
    uint16_t x,
    uint16_t y,
    uint16_t w,
    uint16_t h,
    uint16_t displayW,
    uint16_t displayH,
    bool fullBaseline,
    const uint8_t * bgraPixels,
    uint32_t bgraByteLength,
    uint32_t rowStride
) {
    if (!ivars || !ivars->bulkOutPipe || !ivars->transferBuffer || !ivars->transferMap) {
        return kIOReturnNotReady;
    }
    if (ivars->ioInFlight) {
        return kIOReturnBusy;
    }
    if (!bgraPixels || w == 0 || h == 0 || displayW == 0 || displayH == 0) {
        return kIOReturnBadArgument;
    }
    if (static_cast<uint32_t>(x) + w > displayW || static_cast<uint32_t>(y) + h > displayH) {
        return kIOReturnBadArgument;
    }
    const uint32_t minStride = static_cast<uint32_t>(w) * 4u;
    if (rowStride < minStride || bgraByteLength < static_cast<uint64_t>(rowStride) * h) {
        return kIOReturnBadArgument;
    }

    const uint32_t rgb565Bytes = static_cast<uint32_t>(w) * h * 2u;
    const uint32_t totalBytes = sizeof(PnibFrameHeader) + rgb565Bytes;
    if (rgb565Bytes > PNIB_MAX_PAYLOAD_BYTES || totalBytes > ivars->transferCapacity) {
        return kIOReturnNoSpace;
    }

    const bool sendBaseline = fullBaseline || !ivars->baselineSent;
    if (sendBaseline && (x != 0 || y != 0 || w != displayW || h != displayH)) {
        return kIOReturnBadArgument;
    }

    auto * outBase = reinterpret_cast<uint8_t *>(ivars->transferMap->GetAddress());
    auto * hdr = reinterpret_cast<PnibFrameHeader *>(outBase);
    hdr->magic = PNIB_MAGIC_LE;
    hdr->version = PNIB_PROTOCOL_VERSION;
    hdr->flags = static_cast<uint16_t>(
        PNIB_FLAG_RGB565 | (sendBaseline ? PNIB_FLAG_FULL_BASELINE : 0u)
    );
    hdr->connection_epoch = ivars->connectionEpoch;
    hdr->frame_seq = ++ivars->frameSeq;
    hdr->x = x;
    hdr->y = y;
    hdr->w = w;
    hdr->h = h;
    hdr->display_w = displayW;
    hdr->display_h = displayH;
    hdr->payload_len = rgb565Bytes;

    EncodeBgraRectToRgb565(bgraPixels, rowStride, w, h, outBase + sizeof(PnibFrameHeader));

    ivars->ioInFlight = true;
    kern_return_t ret = ivars->bulkOutPipe->AsyncIO(
        ivars->transferBuffer,
        totalBytes,
        ivars->bulkCompletionAction,
        1500
    );
    if (ret != kIOReturnSuccess) {
        ivars->ioInFlight = false;
        ResyncEndpoint();
        return ret;
    }
    if (sendBaseline) {
        ivars->baselineSent = true;
    }
    return kIOReturnSuccess;
}

void IMPL(PineaUsbDisplayDriver, CompleteBulkOut) {
    (void)action;
    (void)actualByteCount;
    (void)completionTimestamp;
    if (!ivars) {
        return;
    }
    ivars->ioInFlight = false;
    if (status != kIOReturnSuccess && status != kIOReturnAborted) {
        os_log(OS_LOG_DEFAULT, "PineaUsbDisplayDriver: Bulk OUT failed status=0x%x, triggering resync", status);
        ResyncEndpoint();
    }
}

kern_return_t IMPL(PineaUsbDisplayDriver, NewUserClient) {
    (void)type;
    IOService * client = nullptr;
    kern_return_t ret = Create(this, "UserClientProperties", &client);
    if (ret != kIOReturnSuccess) {
        return ret;
    }
    *userClient = OSDynamicCast(IOUserClient, client);
    if (!*userClient) {
        OSSafeReleaseNULL(client);
        return kIOReturnNoMemory;
    }
    return kIOReturnSuccess;
}

// -----------------------------------------------------------------------------
// PineaUsbDisplayUserClient: Pure IOKit IPC from CGVirtualDisplay producer app
// -----------------------------------------------------------------------------

struct PineaUsbDisplayUserClient_IVars {
    PineaUsbDisplayDriver * owner = nullptr;
};

bool PineaUsbDisplayUserClient::init() {
    if (!super::init()) {
        return false;
    }
    ivars = IONewZero(PineaUsbDisplayUserClient_IVars, 1);
    return ivars != nullptr;
}

void PineaUsbDisplayUserClient::free() {
    if (ivars) {
        OSSafeReleaseNULL(ivars->owner);
        IOSafeDeleteNULL(ivars, PineaUsbDisplayUserClient_IVars, 1);
    }
    super::free();
}

kern_return_t IMPL(PineaUsbDisplayUserClient, Start) {
    kern_return_t ret = Start(provider, SUPERDISPATCH);
    if (ret != kIOReturnSuccess) {
        return ret;
    }
    ivars->owner = OSDynamicCast(PineaUsbDisplayDriver, provider);
    if (!ivars->owner) {
        Stop(provider, SUPERDISPATCH);
        return kIOReturnUnsupported;
    }
    ivars->owner->retain();
    return kIOReturnSuccess;
}

kern_return_t IMPL(PineaUsbDisplayUserClient, Stop) {
    return Stop(provider, SUPERDISPATCH);
}

kern_return_t PineaUsbDisplayUserClient::ExternalMethod(
    uint64_t selector,
    IOUserClientMethodArguments * arguments,
    const IOUserClientMethodDispatch * dispatch,
    OSObject * target,
    void * reference
) {
    (void)dispatch;
    (void)target;
    (void)reference;

    if (!ivars || !ivars->owner || !arguments) {
        return kIOReturnNotReady;
    }

    switch (selector) {
    case kUserClientSelectorSetMode: {
        if (!arguments->structureInput || arguments->structureInput->getLength() < sizeof(UserClientModeParams)) {
            return kIOReturnBadArgument;
        }
        const auto * params = reinterpret_cast<const UserClientModeParams *>(arguments->structureInput->getBytesNoCopy());
        return ivars->owner->SetDisplayMode(params->width, params->height, params->refresh_hz, params->format_flags);
    }
    case kUserClientSelectorSubmitFrame: {
        if (!arguments->structureInput || arguments->structureInput->getLength() < sizeof(UserClientFrameParams) ||
            !arguments->structureInputDescriptor) {
            return kIOReturnBadArgument;
        }
        const auto * params = reinterpret_cast<const UserClientFrameParams *>(arguments->structureInput->getBytesNoCopy());
        IOMemoryMap * pixelMap = nullptr;
        kern_return_t ret = arguments->structureInputDescriptor->CreateMapping(0, 0, 0, 0, 0, &pixelMap);
        if (ret != kIOReturnSuccess || !pixelMap) {
            return ret;
        }
        ret = ivars->owner->SubmitVirtualDisplayRect(
            params->x,
            params->y,
            params->w,
            params->h,
            params->display_w,
            params->display_h,
            (params->flags & PNIB_FLAG_FULL_BASELINE) != 0,
            reinterpret_cast<const uint8_t *>(pixelMap->GetAddress()),
            static_cast<uint32_t>(pixelMap->GetLength()),
            params->row_stride
        );
        OSSafeReleaseNULL(pixelMap);
        return ret;
    }
    case kUserClientSelectorResync:
        return ivars->owner->ResyncEndpoint();
    default:
        return kIOReturnUnsupported;
    }
}
