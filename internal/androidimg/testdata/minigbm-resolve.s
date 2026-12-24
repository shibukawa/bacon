// drv_resolve_format_and_use_flags_helper(drv, format w1, use_flags x2, *out_format x3, *out_use_flags x4)
	str	w1, [x3]
	mov	w8, #0x3939
	movk	w8, #0x3739, lsl #16	// DRM_FORMAT_YVU420_ANDROID
	cmp	w1, w8
	b.eq	yvu
	eor	w8, w8, #0x0f000000	// DRM_FORMAT_FLEX_IMPLEMENTATION_DEFINED
	cmp	w1, w8
	b.eq	impl
	eor	w8, w8, #0x01000000	// DRM_FORMAT_FLEX_YCbCr_420_888
	cmp	w1, w8
	b.ne	keep
	tst	x2, #0x1ff		// scanout, cursor, rendering, texture, camera, protected
	b.ne	nv12
	and	x2, x2, #0xffffffffffffdfff	// not BO_USE_HW_VIDEO_DECODER: YV12 is the CPU's
	mov	w8, #0x5659
	movk	w8, #0x3231, lsl #16	// DRM_FORMAT_YVU420
	b	fmt
impl:
	tst	x2, #0xc0
	b.eq	xbgr
nv12:
	mov	w8, #0x564e
	movk	w8, #0x3231, lsl #16	// DRM_FORMAT_NV12
fmt:
	str	w8, [x3]
keep:
	mov	x8, x2
store:
	str	x8, [x4]
	ret
yvu:
	and	x8, x2, #0xfffffffffffffffe
	b	store
xbgr:
	and	x8, x2, #0xffffffffffffbfff
	mov	w9, #0x4258
	movk	w9, #0x3432, lsl #16	// DRM_FORMAT_XBGR8888
	str	w9, [x3]
	b	store
