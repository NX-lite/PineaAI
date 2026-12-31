#pragma once

#include <stddef.h>
#include <stdint.h>

#ifdef __cplusplus
extern "C" {
#endif

// PineaCAM Native USB Bulk Display Wire Protocol ("PNIB" v1)
// Byte-for-byte identical to host-bridge/windows/idd-usb-driver/protocol.h
// and core-go/internal/gud/bulk_idd.go.

#define PNIB_MAGIC_LE              0x42494E50u /* 'P','N','I','B' little-endian */
#define PNIB_PROTOCOL_VERSION      1u

#define PNIB_FLAG_FULL_BASELINE    0x0001u /* Full frame covering (0,0,display_w,display_h) */
#define PNIB_FLAG_LZ4              0x0002u /* Payload is raw LZ4 block (uncompressed = w*h*bpp) */
#define PNIB_FLAG_JPEG             0x0004u /* Payload is JPEG frame bytes */
#define PNIB_FLAG_RGB565           0x0008u /* Pixels are little-endian RGB565 (2 bpp) */
#define PNIB_FLAG_XRGB8888         0x0010u /* Pixels are little-endian BGRX8888 (4 bpp) */

#define PNIB_MAX_FRAME_WIDTH       4096u
#define PNIB_MAX_FRAME_HEIGHT      4096u
#define PNIB_MAX_PAYLOAD_BYTES     (16u * 1024u * 1024u)

// Composite USB device identity (MaixCAM2 ConfigFS + FunctionFS ffs.gud on MI_03)
#define PNIB_USB_VID               0x1D50u
#define PNIB_USB_PID               0x614Du
#define PNIB_USB_INTERFACE_INDEX   3u /* Interface 3: after hid.GS0/1/2 (0..2) */

// EP0 Vendor Control Requests (bmRequestType: 0xC1 IN / 0x41 OUT, Interface recipient)
#define PNIB_REQ_GET_DESCRIPTOR    0x70u /* IN:  32-byte PnibDescriptor */
#define PNIB_REQ_SET_MODE          0x71u /* OUT: 12-byte PnibSetModeReq */
#define PNIB_REQ_RESYNC            0x72u /* OUT: 0-byte or 4-byte uint32 connection_epoch */
#define PNIB_REQ_GET_STATUS        0x73u /* IN:  16-byte PnibDeviceStatus */
#define PNIB_REQ_GET_CONFIG        0x74u /* IN:  16-byte PnibDisplayConfig */

#define PNIB_STATUS_OK             0u
#define PNIB_STATUS_NEED_BASELINE  1u
#define PNIB_STATUS_ERR_INVALID    2u
#define PNIB_STATUS_ERR_BUSY       3u

#ifdef __cplusplus
enum PnibTopologyMode : uint8_t {
#else
typedef enum PnibTopologyMode {
#endif
    PNIB_TOPOLOGY_UNCHANGED = 0u,
    PNIB_TOPOLOGY_CLONE     = 1u,
    PNIB_TOPOLOGY_EXTEND    = 2u,
    PNIB_TOPOLOGY_INTERNAL  = 3u
#ifdef __cplusplus
};
#else
} PnibTopologyMode;
#endif

#pragma pack(push, 1)

typedef struct PnibFrameHeader {
    uint32_t magic;            /* [0..3]   PNIB_MAGIC_LE (0x42494E50) */
    uint16_t version;          /* [4..5]   PNIB_PROTOCOL_VERSION (1) */
    uint16_t flags;            /* [6..7]   PNIB_FLAG_* bitmask */
    uint32_t connection_epoch; /* [8..11]  Monotonic connection/mode epoch */
    uint32_t frame_seq;        /* [12..15] Monotonic per-epoch sequence (>= 1) */
    uint16_t x;                /* [16..17] Dirty rect origin X in pixels */
    uint16_t y;                /* [18..19] Dirty rect origin Y in pixels */
    uint16_t w;                /* [20..21] Dirty rect width in pixels (>= 1) */
    uint16_t h;                /* [22..23] Dirty rect height in pixels (>= 1) */
    uint16_t display_w;        /* [24..25] Active virtual display width */
    uint16_t display_h;        /* [26..27] Active virtual display height */
    uint32_t payload_len;      /* [28..31] Payload bytes immediately following header */
} PnibFrameHeader;

typedef struct PnibDescriptor {
    uint32_t magic;             /* [0..3]   PNIB_MAGIC_LE */
    uint16_t version;           /* [4..5]   PNIB_PROTOCOL_VERSION */
    uint16_t max_width;         /* [6..7]   Maximum supported width */
    uint16_t max_height;        /* [8..9]   Maximum supported height */
    uint16_t preferred_width;   /* [10..11] Preferred width (1280) */
    uint16_t preferred_height;  /* [12..13] Preferred height (720) */
    uint16_t supported_flags;   /* [14..15] Supported PNIB_FLAG_* mask */
    uint32_t max_payload_bytes; /* [16..19] Maximum Bulk OUT payload bytes */
    uint32_t connection_epoch;  /* [20..23] Current device connection epoch */
    uint8_t  reserved[8];       /* [24..31] Reserved (0) */
} PnibDescriptor;

typedef struct PnibSetModeReq {
    uint16_t width;               /* [0..1]   Target display width */
    uint16_t height;              /* [2..3]   Target display height */
    uint16_t refresh_hz;          /* [4..5]   Refresh rate in Hz */
    uint16_t pixel_format_flags;  /* [6..7]   PNIB_FLAG_RGB565 or PNIB_FLAG_JPEG */
    uint32_t connection_epoch;    /* [8..11]  Host epoch */
} PnibSetModeReq;

typedef struct PnibDeviceStatus {
    uint32_t connection_epoch;    /* [0..3]   Current device connection epoch */
    uint32_t last_frame_seq;      /* [4..7]   Last accepted frame_seq */
    uint16_t width;               /* [8..9]   Active framebuffer width */
    uint16_t height;              /* [10..11] Active framebuffer height */
    uint8_t  baseline_complete;   /* [12]     1 if baseline has been received for epoch */
    uint8_t  status_code;         /* [13]     PNIB_STATUS_* */
    uint8_t  desired_topology;    /* [14]     PnibTopologyMode (0=unchanged,1=clone,2=extend,3=internal) */
    uint8_t  config_seq;          /* [15]     0=unconfigured, 1..255 wrapping config seq */
} PnibDeviceStatus;

typedef struct PnibDisplayConfig {
    uint16_t desired_width;       /* [0..1]   Desired virtual width (0 or 640..3840) */
    uint16_t desired_height;      /* [2..3]   Desired virtual height (0 or 480..2160) */
    uint16_t desired_refresh_hz;  /* [4..5]   Desired refresh rate in Hz (0 or 10..120) */
    uint16_t stream_max_width;    /* [6..7]   Max wire stream width (default 1280) */
    uint16_t stream_max_height;   /* [8..9]   Max wire stream height (default 720) */
    uint8_t  desired_topology;    /* [10]     PnibTopologyMode (0..3) */
    uint8_t  config_seq;          /* [11]     1..255 monotonic wrapping config seq */
    uint16_t max_refresh_hz;      /* [12..13] Max wire refresh Hz (default 60) */
    uint16_t reserved;            /* [14..15] Reserved (0) */
} PnibDisplayConfig;

#pragma pack(pop)

#ifdef __cplusplus
#define PNIB_STATIC_ASSERT(cond, msg) static_assert(cond, msg)
#else
#define PNIB_STATIC_ASSERT(cond, msg) _Static_assert(cond, msg)
#endif

PNIB_STATIC_ASSERT(sizeof(PnibFrameHeader) == 32, "PnibFrameHeader must be exactly 32 bytes");
PNIB_STATIC_ASSERT(sizeof(PnibDescriptor) == 32, "PnibDescriptor must be exactly 32 bytes");
PNIB_STATIC_ASSERT(sizeof(PnibSetModeReq) == 12, "PnibSetModeReq must be exactly 12 bytes");
PNIB_STATIC_ASSERT(sizeof(PnibDeviceStatus) == 16, "PnibDeviceStatus must be exactly 16 bytes");
PNIB_STATIC_ASSERT(sizeof(PnibDisplayConfig) == 16, "PnibDisplayConfig must be exactly 16 bytes");

PNIB_STATIC_ASSERT(offsetof(PnibFrameHeader, magic) == 0, "magic offset");
PNIB_STATIC_ASSERT(offsetof(PnibFrameHeader, version) == 4, "version offset");
PNIB_STATIC_ASSERT(offsetof(PnibFrameHeader, flags) == 6, "flags offset");
PNIB_STATIC_ASSERT(offsetof(PnibFrameHeader, connection_epoch) == 8, "connection_epoch offset");
PNIB_STATIC_ASSERT(offsetof(PnibFrameHeader, frame_seq) == 12, "frame_seq offset");
PNIB_STATIC_ASSERT(offsetof(PnibFrameHeader, x) == 16, "x offset");
PNIB_STATIC_ASSERT(offsetof(PnibFrameHeader, y) == 18, "y offset");
PNIB_STATIC_ASSERT(offsetof(PnibFrameHeader, w) == 20, "w offset");
PNIB_STATIC_ASSERT(offsetof(PnibFrameHeader, h) == 22, "h offset");
PNIB_STATIC_ASSERT(offsetof(PnibFrameHeader, display_w) == 24, "display_w offset");
PNIB_STATIC_ASSERT(offsetof(PnibFrameHeader, display_h) == 26, "display_h offset");
PNIB_STATIC_ASSERT(offsetof(PnibFrameHeader, payload_len) == 28, "payload_len offset");
PNIB_STATIC_ASSERT(offsetof(PnibDeviceStatus, desired_topology) == 14, "desired_topology offset");
PNIB_STATIC_ASSERT(offsetof(PnibDeviceStatus, config_seq) == 15, "config_seq offset");
PNIB_STATIC_ASSERT(offsetof(PnibDisplayConfig, desired_width) == 0, "desired_width offset");
PNIB_STATIC_ASSERT(offsetof(PnibDisplayConfig, desired_height) == 2, "desired_height offset");
PNIB_STATIC_ASSERT(offsetof(PnibDisplayConfig, desired_refresh_hz) == 4, "desired_refresh_hz offset");
PNIB_STATIC_ASSERT(offsetof(PnibDisplayConfig, stream_max_width) == 6, "stream_max_width offset");
PNIB_STATIC_ASSERT(offsetof(PnibDisplayConfig, stream_max_height) == 8, "stream_max_height offset");
PNIB_STATIC_ASSERT(offsetof(PnibDisplayConfig, desired_topology) == 10, "config desired_topology offset");
PNIB_STATIC_ASSERT(offsetof(PnibDisplayConfig, config_seq) == 11, "config_seq offset");
PNIB_STATIC_ASSERT(offsetof(PnibDisplayConfig, max_refresh_hz) == 12, "max_refresh_hz offset");
PNIB_STATIC_ASSERT(offsetof(PnibDisplayConfig, reserved) == 14, "reserved offset");

#ifdef __cplusplus
}
#endif
