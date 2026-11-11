//go:build freebsd && amd64 && cgo

package stats

/*
#cgo LDFLAGS: -lvmmapi
#include <sys/types.h>
#include <sys/time.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdlib.h>
#include <string.h>
#include <errno.h>
#include <vmmapi.h>

struct lab_counter { uint64_t value; char *description; };
struct lab_sample { struct timeval at; int count; struct lab_counter *counters; };
static void lab_free(struct lab_sample *s) {
 if (s == NULL) return;
 for (int i = 0; i < s->count; i++) free(s->counters[i].description);
 free(s->counters); free(s);
}
// Fetch and copy library-owned buffers in a single C call. Go serializes calls
// because libvmmapi documents vm_get_stats as not thread safe.
static struct lab_sample *lab_read(const char *name, int id, int *error) {
 struct vmctx *ctx = vm_open(name);
 if (!ctx) { *error = errno ? errno : EIO; return NULL; }
 struct vcpu *vcpu = vm_vcpu_open(ctx, id);
 if (!vcpu) { *error = errno ? errno : EIO; vm_close(ctx); return NULL; }
 struct lab_sample *s = calloc(1, sizeof(*s));
 if (!s) { *error = ENOMEM; goto done; }
 int n = 0;
 uint64_t *values = vm_get_stats(vcpu, &s->at, &n);
 if (!values || n < 0 || n > 65536) { *error = errno ? errno : EIO; goto fail; }
 s->counters = calloc(n ? n : 1, sizeof(*s->counters));
 if (!s->counters) { *error = ENOMEM; goto fail; }
 s->count = n;
 // Copy every counter before calls which might reuse internal storage.
 for (int i = 0; i < n; i++) s->counters[i].value = values[i];
 for (int i = 0; i < n; i++) {
  const char *d = vm_get_stat_desc(ctx, i);
  if (d && !(s->counters[i].description = strdup(d))) { *error = ENOMEM; goto fail; }
 }
 goto done;
fail:
 lab_free(s); s = NULL;
done:
 vm_vcpu_close(vcpu); vm_close(ctx); return s;
}
*/
import "C"
import (
	"fmt"
	"strings"
	"sync"
	"syscall"
	"unsafe"
)

var nativeMu sync.Mutex

func Read(name string, cpus uint16) (VMStats, error) {
	out := VMStats{Name: name, VCPUs: []VCPUStats{}}
	if strings.ContainsRune(name, 0) || cpus == 0 {
		return out, fmt.Errorf("invalid stats request")
	}
	nativeMu.Lock()
	defer nativeMu.Unlock()
	n := C.CString(name)
	defer C.free(unsafe.Pointer(n))
	for id := uint16(0); id < cpus; id++ {
		var code C.int
		s := C.lab_read(n, C.int(id), &code)
		if s == nil {
			return out, fmt.Errorf("libvmmapi: %w", syscall.Errno(code))
		}
		v := VCPUStats{ID: id, SampledAt: SampleTime{Seconds: int64(s.at.tv_sec), Microseconds: int64(s.at.tv_usec)}, Counters: []Counter{}}
		for i, c := range unsafe.Slice(s.counters, int(s.count)) {
			desc := fmt.Sprintf("stat_%d", i)
			if c.description != nil {
				desc = C.GoString(c.description)
			}
			v.Counters = append(v.Counters, Counter{Index: uint64(i), Description: desc, Value: uint64(c.value)})
		}
		C.lab_free(s)
		out.VCPUs = append(out.VCPUs, v)
	}
	return out, nil
}
