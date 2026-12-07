//go:build darwin

package core

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework Foundation
#import <Foundation/Foundation.h>
#include <stdlib.h>
#include <string.h>

// ftport_trash moves path to the Trash of its volume; NULL on success,
// otherwise an error message to free.
static char *ftport_trash(const char *path) {
	@autoreleasepool {
		NSURL *u = [NSURL fileURLWithPath:[NSString stringWithUTF8String:path]];
		NSError *err = nil;
		if ([[NSFileManager defaultManager] trashItemAtURL:u resultingItemURL:nil error:&err]) {
			return NULL;
		}
		return strdup(err.localizedDescription.UTF8String ?: "unknown error");
	}
}
*/
import "C"

import (
	"fmt"
	"unsafe"
)

// MoveToTrash moves a local file or folder to the Trash, as the Finder does,
// so it can be put back.
func MoveToTrash(p string) error {
	cs := C.CString(p)
	defer C.free(unsafe.Pointer(cs))
	if msg := C.ftport_trash(cs); msg != nil {
		defer C.free(unsafe.Pointer(msg))
		return fmt.Errorf("non riesco a spostarlo nel Cestino: %s", C.GoString(msg))
	}
	return nil
}
