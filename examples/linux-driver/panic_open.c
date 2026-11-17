// SPDX-License-Identifier: GPL-2.0
/*
 * panic_open: a deliberately broken misc device for vmlab's Linux example.
 * It creates root-only /dev/panic_open and panics on the first open with a
 * unique build ID, so a crash can be matched to the exact deployed build.
 */
#include <linux/atomic.h>
#include <linux/fs.h>
#include <linux/miscdevice.h>
#include <linux/module.h>
#include <linux/panic.h>

#ifndef PANIC_OPEN_BUILD_ID
#define PANIC_OPEN_BUILD_ID "manual"
#endif

static atomic_t panic_open_seen = ATOMIC_INIT(0);

static noinline int panic_open_open(struct inode *inode, struct file *file)
{
	if (atomic_cmpxchg(&panic_open_seen, 0, 1) == 0)
		panic("panic_open: intentional first-open panic build=%s",
		      PANIC_OPEN_BUILD_ID);
	return -EBUSY;
}

static const struct file_operations panic_open_fops = {
	.owner = THIS_MODULE,
	.open = panic_open_open,
};

static struct miscdevice panic_open_dev = {
	.minor = MISC_DYNAMIC_MINOR,
	.name = "panic_open",
	.fops = &panic_open_fops,
	.mode = 0600,
};

static int __init panic_open_init(void)
{
	int err = misc_register(&panic_open_dev);

	if (!err)
		pr_info("panic_open: loaded build=%s; first open will panic\n",
			PANIC_OPEN_BUILD_ID);
	return err;
}

static void __exit panic_open_exit(void)
{
	misc_deregister(&panic_open_dev);
}

module_init(panic_open_init);
module_exit(panic_open_exit);
MODULE_DESCRIPTION("vmlab example: panic on first open");
MODULE_LICENSE("GPL");
