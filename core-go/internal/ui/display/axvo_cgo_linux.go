//go:build linux && cgo

package display

/*
#cgo LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <string.h>

typedef int      (*fn_void_t)(void);
typedef int      (*fn_dev_t)(uint32_t);
typedef int      (*fn_setpub_t)(uint32_t, const void *);
typedef int      (*fn_bind_t)(uint32_t, uint32_t);
typedef int      (*fn_memalloc_t)(uint64_t *, void **, uint32_t, uint32_t, const char *);
typedef int      (*fn_memfree_t)(uint64_t, void *);
typedef uint32_t (*fn_poolcreate_t)(const void *);
typedef int      (*fn_pooldestroy_t)(uint32_t);
typedef int      (*fn_vlayer_create_t)(uint32_t *);
typedef int      (*fn_vlayer_attr_t)(uint32_t, const void *);
typedef int      (*fn_chn_attr_t)(uint32_t, uint32_t, const void *);
typedef int      (*fn_sendframe_t)(uint32_t, uint32_t, const void *, int32_t);

typedef struct {
    uint64_t meta_size;
    uint64_t blk_size;
    uint32_t blk_cnt;
    uint32_t is_merge_mode;
    uint32_t cache_mode;
    char     partition_name[32];
} ax_pool_cfg_t;

typedef struct {
    void *sys_lib;
    void *vo_lib;

    fn_void_t          sys_init;
    fn_void_t          sys_deinit;
    fn_memalloc_t      sys_mem_alloc;
    fn_memfree_t       sys_mem_free;
    fn_poolcreate_t    pool_create;
    fn_pooldestroy_t   pool_destroy;

    fn_void_t          vo_init;
    fn_void_t          vo_deinit;
    fn_setpub_t        vo_set_pub;
    fn_dev_t           vo_enable;
    fn_dev_t           vo_disable;
    fn_bind_t          vo_bind_gfx;
    fn_bind_t          vo_unbind_gfx;

    fn_vlayer_create_t vo_create_vlayer;
    fn_dev_t           vo_destroy_vlayer;
    fn_vlayer_attr_t   vo_set_vlayer_attr;
    fn_bind_t          vo_bind_vlayer;
    fn_bind_t          vo_unbind_vlayer;
    fn_dev_t           vo_enable_vlayer;
    fn_dev_t           vo_disable_vlayer;
    fn_chn_attr_t      vo_set_chn_attr;
    fn_bind_t          vo_enable_chn;
    fn_bind_t          vo_disable_chn;
    fn_sendframe_t     vo_send_frame;

    int active;
    int bound;

    // VideoLayer V0 state (NV12 480x640)
    int      video_active;
    uint32_t pool_id;
    uint32_t vlayer;
    uint64_t buf_phy[2];
    void    *buf_vir[2];
    uint32_t buf_size;
} axvo_ctx_t;

static axvo_ctx_t g_axvo;

static int axvo_load_libs(void) {
    if (!g_axvo.sys_lib) {
        g_axvo.sys_lib = dlopen("/opt/lib/libax_sys.so", RTLD_LAZY | RTLD_GLOBAL);
        if (!g_axvo.sys_lib) return -101;
    }
    if (!g_axvo.vo_lib) {
        g_axvo.vo_lib = dlopen("/opt/lib/libax_vo.so", RTLD_LAZY | RTLD_LOCAL);
        if (!g_axvo.vo_lib) return -102;
    }
    g_axvo.sys_init          = (fn_void_t)dlsym(g_axvo.sys_lib, "AX_SYS_Init");
    g_axvo.sys_deinit        = (fn_void_t)dlsym(g_axvo.sys_lib, "AX_SYS_Deinit");
    g_axvo.sys_mem_alloc     = (fn_memalloc_t)dlsym(g_axvo.sys_lib, "AX_SYS_MemAlloc");
    g_axvo.sys_mem_free      = (fn_memfree_t)dlsym(g_axvo.sys_lib, "AX_SYS_MemFree");
    g_axvo.pool_create       = (fn_poolcreate_t)dlsym(g_axvo.sys_lib, "AX_POOL_CreatePool");
    g_axvo.pool_destroy      = (fn_pooldestroy_t)dlsym(g_axvo.sys_lib, "AX_POOL_DestroyPool");

    g_axvo.vo_init           = (fn_void_t)dlsym(g_axvo.vo_lib, "AX_VO_Init");
    g_axvo.vo_deinit         = (fn_void_t)dlsym(g_axvo.vo_lib, "AX_VO_Deinit");
    g_axvo.vo_set_pub        = (fn_setpub_t)dlsym(g_axvo.vo_lib, "AX_VO_SetPubAttr");
    g_axvo.vo_enable         = (fn_dev_t)dlsym(g_axvo.vo_lib, "AX_VO_Enable");
    g_axvo.vo_disable        = (fn_dev_t)dlsym(g_axvo.vo_lib, "AX_VO_Disable");
    g_axvo.vo_bind_gfx       = (fn_bind_t)dlsym(g_axvo.vo_lib, "AX_VO_BindGraphicLayer");
    g_axvo.vo_unbind_gfx     = (fn_bind_t)dlsym(g_axvo.vo_lib, "AX_VO_UnBindGraphicLayer");

    g_axvo.vo_create_vlayer  = (fn_vlayer_create_t)dlsym(g_axvo.vo_lib, "AX_VO_CreateVideoLayer");
    g_axvo.vo_destroy_vlayer = (fn_dev_t)dlsym(g_axvo.vo_lib, "AX_VO_DestroyVideoLayer");
    g_axvo.vo_set_vlayer_attr= (fn_vlayer_attr_t)dlsym(g_axvo.vo_lib, "AX_VO_SetVideoLayerAttr");
    g_axvo.vo_bind_vlayer    = (fn_bind_t)dlsym(g_axvo.vo_lib, "AX_VO_BindVideoLayer");
    g_axvo.vo_unbind_vlayer  = (fn_bind_t)dlsym(g_axvo.vo_lib, "AX_VO_UnBindVideoLayer");
    g_axvo.vo_enable_vlayer  = (fn_dev_t)dlsym(g_axvo.vo_lib, "AX_VO_EnableVideoLayer");
    g_axvo.vo_disable_vlayer = (fn_dev_t)dlsym(g_axvo.vo_lib, "AX_VO_DisableVideoLayer");
    g_axvo.vo_set_chn_attr   = (fn_chn_attr_t)dlsym(g_axvo.vo_lib, "AX_VO_SetChnAttr");
    g_axvo.vo_enable_chn     = (fn_bind_t)dlsym(g_axvo.vo_lib, "AX_VO_EnableChn");
    g_axvo.vo_disable_chn    = (fn_bind_t)dlsym(g_axvo.vo_lib, "AX_VO_DisableChn");
    g_axvo.vo_send_frame     = (fn_sendframe_t)dlsym(g_axvo.vo_lib, "AX_VO_SendFrame");

    if (!g_axvo.sys_init || !g_axvo.vo_init || !g_axvo.vo_set_pub || !g_axvo.vo_enable || !g_axvo.vo_bind_gfx) {
        return -103;
    }
    return 0;
}

static int axvo_prepare(void) {
    if (g_axvo.active) {
        return 0;
    }
    int lr = axvo_load_libs();
    if (lr != 0) return lr;

    int r = g_axvo.sys_init();
    if (r != 0) return r;
    r = g_axvo.vo_init();
    if (r != 0) return r;

    // Exact MaixCAM2 480x640@59 MIPI DSI pub attr captured from live AX_VO_GetPubAttr(0).
    uint32_t pub[16] = {
        0x0, 0x4, 0x0, 0x27,
        0x0, 0x0, 0x1e0280, 0x1e0001e,
        0x1e001e, 0x0, 0x0, 0xa0030,
        0x60ae, 0x1, 0x0, 0x1,
    };
    r = g_axvo.vo_set_pub(0, pub);
    if (r != 0) return r;
    r = g_axvo.vo_enable(0);
    if (r != 0) return r;
    g_axvo.active = 1;
    return 0;
}

static int axvo_bind_gfx(void) {
    if (!g_axvo.active || !g_axvo.vo_bind_gfx) return -104;
    if (g_axvo.bound) return 0;
    int r = g_axvo.vo_bind_gfx(0, 0);
    if (r == 0) g_axvo.bound = 1;
    return r;
}

static void axvo_cleanup(void) {
    if (g_axvo.bound && g_axvo.vo_unbind_gfx) {
        g_axvo.vo_unbind_gfx(0, 0);
        g_axvo.bound = 0;
    }
    if (g_axvo.active) {
        if (g_axvo.vo_disable) g_axvo.vo_disable(0);
        if (g_axvo.vo_deinit) g_axvo.vo_deinit();
        if (g_axvo.sys_deinit) g_axvo.sys_deinit();
        g_axvo.active = 0;
    }
}

static void axvo_video_cleanup(void) {
    if (g_axvo.video_active) {
        if (g_axvo.vo_disable_chn)    g_axvo.vo_disable_chn(g_axvo.vlayer, 0);
        if (g_axvo.vo_disable_vlayer) g_axvo.vo_disable_vlayer(g_axvo.vlayer);
        if (g_axvo.vo_unbind_vlayer)  g_axvo.vo_unbind_vlayer(g_axvo.vlayer, 0);
        if (g_axvo.vo_destroy_vlayer) g_axvo.vo_destroy_vlayer(g_axvo.vlayer);
        g_axvo.video_active = 0;
    }
    for (int i = 0; i < 2; i++) {
        if (g_axvo.buf_phy[i] && g_axvo.buf_vir[i] && g_axvo.sys_mem_free) {
            g_axvo.sys_mem_free(g_axvo.buf_phy[i], g_axvo.buf_vir[i]);
        }
        g_axvo.buf_phy[i] = 0;
        g_axvo.buf_vir[i] = NULL;
    }
    if (g_axvo.pool_id != 0xFFFFFFFF && g_axvo.pool_destroy) {
        g_axvo.pool_destroy(g_axvo.pool_id);
        g_axvo.pool_id = 0xFFFFFFFF;
    }
    axvo_cleanup();
}

static int axvo_video_init(uint32_t width, uint32_t height) {
    if (g_axvo.video_active) {
        return 0;
    }
    g_axvo.pool_id = 0xFFFFFFFF;

    int r = axvo_prepare();
    if (r != 0) return r;

    if (!g_axvo.sys_mem_alloc || !g_axvo.sys_mem_free ||
        !g_axvo.pool_create || !g_axvo.pool_destroy ||
        !g_axvo.vo_create_vlayer || !g_axvo.vo_destroy_vlayer ||
        !g_axvo.vo_set_vlayer_attr || !g_axvo.vo_bind_vlayer ||
        !g_axvo.vo_unbind_vlayer || !g_axvo.vo_enable_vlayer ||
        !g_axvo.vo_disable_vlayer || !g_axvo.vo_set_chn_attr ||
        !g_axvo.vo_enable_chn || !g_axvo.vo_disable_chn ||
        !g_axvo.vo_send_frame) {
        axvo_video_cleanup();
        return -105;
    }

    uint32_t frame_size = (width * height * 3) / 2;
    ax_pool_cfg_t pcfg;
    memset(&pcfg, 0, sizeof(pcfg));
    pcfg.blk_size = frame_size;
    pcfg.blk_cnt = 5;
    strncpy(pcfg.partition_name, "anonymous", sizeof(pcfg.partition_name) - 1);

    g_axvo.pool_id = g_axvo.pool_create(&pcfg);
    if (g_axvo.pool_id == 0xFFFFFFFF) {
        axvo_video_cleanup();
        return -106;
    }

    uint32_t layer = 0;
    r = g_axvo.vo_create_vlayer(&layer);
    if (r != 0) {
        axvo_video_cleanup();
        return r;
    }
    g_axvo.vlayer = layer;

    // AX_VO_VIDEO_LAYER_ATTR_T (76 bytes): 480x640, enPixFmt=3 (NV12), enSyncMode=1, u32PoolId, 60fps.
    uint32_t la[19];
    memset(la, 0, sizeof(la));
    la[0]  = width;
    la[1]  = height;
    la[4]  = 3; // AX_FORMAT_YUV420_SEMIPLANAR (NV12)
    la[9]  = 1; // AX_VO_LAYER_SYNC_NORMAL
    la[12] = g_axvo.pool_id;
    la[18] = 0x42700000; // 60.0f

    r = g_axvo.vo_set_vlayer_attr(layer, la);
    if (r != 0) { axvo_video_cleanup(); return r; }

    r = g_axvo.vo_bind_vlayer(layer, 0);
    if (r != 0) { axvo_video_cleanup(); return r; }

    r = g_axvo.vo_enable_vlayer(layer);
    if (r != 0) { axvo_video_cleanup(); return r; }

    // AX_VO_CHN_ATTR_T (32 bytes): rect(0,0,480,640), fifoDepth=3, priority=0, bKeepPrevFr=1, bInUseFrOutput=0.
    uint32_t ca[8] = {0, 0, width, height, 3, 0, 1, 0};
    r = g_axvo.vo_set_chn_attr(layer, 0, ca);
    if (r != 0) { axvo_video_cleanup(); return r; }

    r = g_axvo.vo_enable_chn(layer, 0);
    if (r != 0) { axvo_video_cleanup(); return r; }

    g_axvo.buf_size = frame_size;
    for (int i = 0; i < 2; i++) {
        r = g_axvo.sys_mem_alloc(&g_axvo.buf_phy[i], &g_axvo.buf_vir[i], frame_size, 16, "pinea_ui");
        if (r != 0 || !g_axvo.buf_vir[i]) {
            axvo_video_cleanup();
            return r != 0 ? r : -107;
        }
        // Initialize neutral black BT.601 frame (Y=16, UV=128).
        memset(g_axvo.buf_vir[i], 16, width * height);
        memset((uint8_t *)g_axvo.buf_vir[i] + (width * height), 128, (width * height) / 2);
    }

    g_axvo.video_active = 1;
    return 0;
}

static void *axvo_video_buf_vir(int idx) {
    if (idx < 0 || idx > 1 || !g_axvo.video_active) return NULL;
    return g_axvo.buf_vir[idx];
}

static int axvo_video_send(int idx, uint32_t width, uint32_t height, uint64_t seq) {
    if (!g_axvo.video_active || idx < 0 || idx > 1 || !g_axvo.buf_vir[idx]) return -108;

    uint32_t y_size = width * height;
    uint64_t phy0 = g_axvo.buf_phy[idx];
    uint64_t phy1 = phy0 + y_size;
    uint64_t vir0 = (uint64_t)(uintptr_t)g_axvo.buf_vir[idx];
    uint64_t vir1 = vir0 + y_size;

    uint8_t vf[232];
    memset(vf, 0, sizeof(vf));

    uint32_t hdr[4] = {width, height, 3, 0}; // w, h, NV12, PROGRESSIVE
    memcpy(vf + 0, hdr, sizeof(hdr));

    uint32_t strides[3] = {width, width, 0};
    memcpy(vf + 32, strides, sizeof(strides));

    uint64_t phys[3] = {phy0, phy1, 0};
    memcpy(vf + 56, phys, sizeof(phys));

    uint64_t virs[3] = {vir0, vir1, 0};
    memcpy(vf + 80, virs, sizeof(virs));

    uint32_t blkids[3] = {0xFFFFFFFFu, 0xFFFFFFFFu, 0xFFFFFFFFu};
    memcpy(vf + 104, blkids, sizeof(blkids));

    memcpy(vf + 152, &seq, sizeof(seq));
    memcpy(vf + 224, &g_axvo.buf_size, sizeof(g_axvo.buf_size));

    __sync_synchronize();
    return g_axvo.vo_send_frame(g_axvo.vlayer, 0, vf, 100);
}
*/
import "C"
import (
	"fmt"
	"unsafe"
)

func axvoPrepare() error {
	rc := int(C.axvo_prepare())
	if rc != 0 {
		return fmt.Errorf("axvo prepare failed: %#x", uint32(rc))
	}
	return nil
}

func axvoBindGraphicLayer() error {
	rc := int(C.axvo_bind_gfx())
	if rc != 0 {
		return fmt.Errorf("axvo bind graphic layer failed: %#x", uint32(rc))
	}
	return nil
}

func axvoClose() {
	C.axvo_cleanup()
}

func axvoVideoInit() error {
	rc := int(C.axvo_video_init(C.uint32_t(PanelW), C.uint32_t(PanelH)))
	if rc != 0 {
		return fmt.Errorf("axvo video init failed: %#x", uint32(rc))
	}
	return nil
}

func axvoVideoBufferSlices(idx int) ([]byte, []byte, error) {
	p := C.axvo_video_buf_vir(C.int(idx))
	if p == nil {
		return nil, nil, fmt.Errorf("axvo video buffer %d unavailable", idx)
	}
	total := (PanelW * PanelH * 3) / 2
	buf := unsafe.Slice((*byte)(p), total)
	ySize := PanelW * PanelH
	return buf[:ySize], buf[ySize:total], nil
}

func axvoVideoSend(idx int, seq uint64) error {
	rc := int(C.axvo_video_send(C.int(idx), C.uint32_t(PanelW), C.uint32_t(PanelH), C.uint64_t(seq)))
	if rc != 0 {
		return fmt.Errorf("axvo video send failed: %#x", uint32(rc))
	}
	return nil
}

func axvoVideoClose() {
	C.axvo_video_cleanup()
}
