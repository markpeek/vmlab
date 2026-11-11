#include <sys/param.h>
#include <sys/systm.h>
#include <sys/conf.h>
#include <sys/kernel.h>
#include <sys/module.h>

#include <machine/atomic.h>

#ifndef PANIC_OPEN_BUILD_ID
#define PANIC_OPEN_BUILD_ID "manual"
#endif

static d_open_t panic_open_open;
static struct cdev *panic_open_dev;
static volatile u_int panic_open_seen;

static int panic_open_open(struct cdev *dev, int oflags, int devtype,
    struct thread *td) __noinline;

static int
panic_open_open(struct cdev *dev __unused, int oflags __unused,
    int devtype __unused, struct thread *td __unused)
{
	if (atomic_cmpset_int(&panic_open_seen, 0, 1))
		panic("panic_open: intentional first-open panic build=%s",
		    PANIC_OPEN_BUILD_ID);

	return (EBUSY);
}

static struct cdevsw panic_open_cdevsw = {
	.d_version = D_VERSION,
	.d_open = panic_open_open,
	.d_name = "panic_open",
};

static int
panic_open_modevent(module_t module __unused, int event, void *arg __unused)
{
	switch (event) {
	case MOD_LOAD:
		panic_open_seen = 0;
		panic_open_dev = make_dev(&panic_open_cdevsw, 0, UID_ROOT,
		    GID_WHEEL, 0600, "panic_open");
		if (panic_open_dev == NULL)
			return (ENXIO);
		uprintf("panic_open: loaded build=%s; first open will panic\n",
		    PANIC_OPEN_BUILD_ID);
		return (0);
	case MOD_UNLOAD:
		if (panic_open_dev != NULL)
			destroy_dev(panic_open_dev);
		panic_open_dev = NULL;
		return (0);
	default:
		return (EOPNOTSUPP);
	}
}

DEV_MODULE(panic_open, panic_open_modevent, NULL);
