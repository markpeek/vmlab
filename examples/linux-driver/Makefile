# Build against the kernel tree registered as the VM's symbol set:
#   make KDIR=/path/to/linux BUILD_ID=$(date +%s)
obj-m := panic_open.o
BUILD_ID ?= manual
ccflags-y := -O1 -fno-omit-frame-pointer -g -DPANIC_OPEN_BUILD_ID=\"$(BUILD_ID)\"

ifneq ($(KERNELRELEASE),)
# Invoked by kbuild.
else
ifndef KDIR
$(error KDIR must name the matching kernel build tree)
endif
all:
	$(MAKE) -C $(KDIR) M=$(CURDIR) modules
clean:
	$(MAKE) -C $(KDIR) M=$(CURDIR) clean
endif
