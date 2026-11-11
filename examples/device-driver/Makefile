KMOD= panic_open
SRCS= panic_open.c

.if !defined(KERNBUILDDIR)
.error KERNBUILDDIR must name the matching kernel build directory
.endif

BUILD_ID?= manual
DEBUG_FLAGS?= -g
CFLAGS+= -O0 -fno-omit-frame-pointer
CFLAGS+= -DPANIC_OPEN_BUILD_ID=\"${BUILD_ID}\"

.include <bsd.kmod.mk>
