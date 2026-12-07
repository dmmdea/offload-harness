//go:build windows

package gpulease

import (
	"encoding/binary"
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

// processTreeImpl enumerates the process table with a Toolhelp snapshot (parent links need no
// access to the processes themselves), selects root's descendants, and reads the command line
// of each from its PEB where the right is granted.
func processTreeImpl(root int) ([]TreeProc, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, fmt.Errorf("process snapshot: %w", err)
	}
	defer windows.CloseHandle(snap)

	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := windows.Process32First(snap, &pe); err != nil {
		return nil, fmt.Errorf("process snapshot: %w", err)
	}
	var table []TreeProc
	for {
		table = append(table, TreeProc{PID: int(pe.ProcessID), PPID: int(pe.ParentProcessID)})
		if err := windows.Process32Next(snap, &pe); err != nil {
			break // ERROR_NO_MORE_FILES ends the walk
		}
	}
	starts := map[int]int64{}
	start := func(pid int) (int64, bool) {
		if v, ok := starts[pid]; ok {
			return v, v != 0
		}
		v, ok := processStart(pid)
		if !ok {
			v = 0
		}
		starts[pid] = v
		return v, ok
	}
	out := descendantsOf(root, table, start)
	for i := range out {
		if v, ok := start(out[i].PID); ok {
			out[i].StartMs = v
		}
		out[i].Cmdline = commandLineOf(uint32(out[i].PID))
	}
	return out, nil
}

// commandLineOf reads a process's command line from its PEB. "" when it cannot be read: a
// process in another security context, an exited one, or a 32-bit process on a 64-bit host
// (whose PEB has another layout, and which is never a ComfyUI interpreter here).
//
// Remote PEB / RTL_USER_PROCESS_PARAMETERS structures are read into pointer-free byte buffers
// using ABI offsets from golang.org/x/sys/windows so Go's GC never sees foreign virtual
// addresses stored in typed Go pointer fields.
func commandLineOf(pid uint32) string {
	const access = windows.PROCESS_QUERY_INFORMATION | windows.PROCESS_VM_READ
	h, err := windows.OpenProcess(access, false, pid)
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)

	var pbiWords [(unsafe.Sizeof(windows.PROCESS_BASIC_INFORMATION{}) + 7) / 8]uint64
	pbiBuf := unsafe.Slice((*byte)(unsafe.Pointer(&pbiWords[0])), unsafe.Sizeof(windows.PROCESS_BASIC_INFORMATION{}))
	var retLen uint32
	if err := windows.NtQueryInformationProcess(h, windows.ProcessBasicInformation, unsafe.Pointer(&pbiWords[0]), uint32(len(pbiBuf)), &retLen); err != nil {
		return ""
	}
	pebAddr := readUintptrLE(pbiBuf[unsafe.Offsetof(windows.PROCESS_BASIC_INFORMATION{}.PebBaseAddress):])
	if pebAddr == 0 {
		return ""
	}
	var n uintptr
	var pebWords [(unsafe.Sizeof(windows.PEB{}) + 7) / 8]uint64
	pebBuf := unsafe.Slice((*byte)(unsafe.Pointer(&pebWords[0])), unsafe.Sizeof(windows.PEB{}))
	if err := windows.ReadProcessMemory(h, pebAddr, &pebBuf[0], uintptr(len(pebBuf)), &n); err != nil {
		return ""
	}
	paramsAddr := readUintptrLE(pebBuf[unsafe.Offsetof(windows.PEB{}.ProcessParameters):])
	if paramsAddr == 0 {
		return ""
	}
	var paramsWords [(unsafe.Sizeof(windows.RTL_USER_PROCESS_PARAMETERS{}) + 7) / 8]uint64
	paramsBuf := unsafe.Slice((*byte)(unsafe.Pointer(&paramsWords[0])), unsafe.Sizeof(windows.RTL_USER_PROCESS_PARAMETERS{}))
	if err := windows.ReadProcessMemory(h, paramsAddr, &paramsBuf[0], uintptr(len(paramsBuf)), &n); err != nil {
		return ""
	}
	const (
		clOff    = unsafe.Offsetof(windows.RTL_USER_PROCESS_PARAMETERS{}.CommandLine)
		clLenOff = clOff + unsafe.Offsetof(windows.NTUnicodeString{}.Length)
		clBufOff = clOff + unsafe.Offsetof(windows.NTUnicodeString{}.Buffer)
	)
	clLen := binary.LittleEndian.Uint16(paramsBuf[clLenOff:])
	clBuf := readUintptrLE(paramsBuf[clBufOff:])
	if clLen < 2 || clBuf == 0 {
		return ""
	}
	// Truncate an odd trailing byte cleanly so we never panic on clLen == 1 or write OOB.
	nBytes := int(clLen) &^ 1
	raw := make([]byte, nBytes)
	if err := windows.ReadProcessMemory(h, clBuf, &raw[0], uintptr(nBytes), &n); err != nil {
		return ""
	}
	if int(n) < len(raw) {
		raw = raw[:int(n)&^1]
	}
	return decodeUTF16LE(raw)
}

func readUintptrLE(b []byte) uintptr {
	if unsafe.Sizeof(uintptr(0)) == 8 {
		return uintptr(binary.LittleEndian.Uint64(b))
	}
	return uintptr(binary.LittleEndian.Uint32(b))
}

func decodeUTF16LE(raw []byte) string {
	n := len(raw) / 2
	if n == 0 {
		return ""
	}
	u16 := make([]uint16, n)
	for i := 0; i < n; i++ {
		u16[i] = binary.LittleEndian.Uint16(raw[i*2:])
	}
	return windows.UTF16ToString(u16)
}

// startUnixMs: on Windows a TreeProc.StartMs is already the process creation time in Unix
// milliseconds (procstart_windows.go).
func startUnixMs(startMs int64) (int64, bool) { return startMs, true }
