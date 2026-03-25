package main

import (
	"encoding/binary"
	"fmt"
	"os"
	"strconv"
	"time"

	hid "github.com/sstallion/go-hid"
)

const (
	logitechVID = 0x046d

	g703HeroWiredPID = 0xc090
	g703WiredPID     = 0xc087
	g703ReceiverPID  = 0xc539

	reportShort = 0x10
	reportLong  = 0x11
	shortMsgLen = 7
	longMsgLen  = 20

	featureBatteryVoltage = 0x1001
	swID                  = 0x0A
	vendorUsagePage       = 0xFF00

	// Empirically derived offset: while charging via CC, the terminal voltage
	// reads ~325 mV above the open-circuit voltage for the same SoC.
	chargingVoltageOffset = 325

	// Your --list shows receiver exposes multiple vendor-page collections
	// (usage=0x0001/0x0002/0x0004) on the same interface.
	// In practice HID++ tends to work on usage 0x0001.
	defaultHIDPPUsage = 0x0001
)

type connection struct {
	pid    uint16
	devIdx byte
	label  string
}

var connections = []connection{
	{g703HeroWiredPID, 0xFF, "wired"},
	{g703WiredPID, 0xFF, "wired"},
	{g703ReceiverPID, 0x01, "wireless"},
}

type batteryState struct {
	voltage    uint16
	percent    int
	charging   bool
	chargeFull bool
}

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 && args[0] == "--list" {
		return listDevices()
	}

	debug := false
	if len(args) > 0 && args[0] == "--debug" {
		debug = true
		args = args[1:]
	}

	// Advanced: override which vendor usage to use (0 = any vendor usage)
	// Example: mbat --usage 0x0001
	usage := uint16(defaultHIDPPUsage)
	if len(args) >= 2 && args[0] == "--usage" {
		u, err := parseU16(args[1])
		if err != nil {
			return fmt.Errorf("invalid --usage %q: %w", args[1], err)
		}
		usage = u
		args = args[2:]
	}

	bat, connLabel, err := pollBattery(usage, debug)
	if err != nil {
		return err
	}

	status := "discharging"
	if bat.chargeFull {
		status = "full"
	} else if bat.charging {
		status = "charging"
	}

	fmt.Printf("G703 (%s): %d%% [%s] (%d mV)\n",
		connLabel, bat.percent, status, bat.voltage)
	return nil
}

func pollBattery(usage uint16, debug bool) (batteryState, string, error) {
	if err := hid.Init(); err != nil {
		return batteryState{}, "", fmt.Errorf("init hidapi: %w", err)
	}
	defer hid.Exit()

	for _, conn := range connections {
		for _, path := range findHIDPPPaths(conn.pid, usage) {
			dev, err := hid.OpenPath(path)
			if err != nil {
				continue
			}

			bat, err := readBattery(dev, conn.devIdx, debug)
			dev.Close()
			if err != nil {
				continue
			}
			return bat, conn.label, nil
		}
	}

	return batteryState{}, "", fmt.Errorf("G703 not found")
}

func listDevices() error {
	if err := hid.Init(); err != nil {
		return err
	}
	defer hid.Exit()

	fmt.Println("Logitech HID devices:")
	return hid.Enumerate(logitechVID, hid.ProductIDAny, func(info *hid.DeviceInfo) error {
		fmt.Printf("  PID=0x%04x  usage_page=0x%04x  usage=0x%04x  iface=%d  %q  path=%s\n",
			info.ProductID, info.UsagePage, info.Usage, info.InterfaceNbr, info.ProductStr, info.Path)
		return nil
	})
}

func findHIDPPPaths(pid uint16, usage uint16) []string {
	var paths []string
	hid.Enumerate(logitechVID, pid, func(info *hid.DeviceInfo) error {
		if info.UsagePage != vendorUsagePage {
			return nil
		}
		if usage != 0 && info.Usage != usage {
			return nil
		}
		paths = append(paths, info.Path)
		return nil
	})
	return paths
}

func readBattery(dev *hid.Device, devIdx byte, debug bool) (batteryState, error) {
	featureIdx, err := getFeatureIndex(dev, devIdx, featureBatteryVoltage, debug)
	if err != nil {
		return batteryState{}, fmt.Errorf("battery voltage feature: %w", err)
	}

	// Use long reports consistently (your debug shows the receiver responds with 0x11).
	msg := make([]byte, longMsgLen)
	msg[0] = reportLong
	msg[1] = devIdx
	msg[2] = featureIdx
	msg[3] = swID

	resp, err := hidppExchange(dev, msg, debug)
	if err != nil {
		return batteryState{}, err
	}
	if len(resp) < shortMsgLen {
		return batteryState{}, fmt.Errorf("short HID++ response (%d bytes)", len(resp))
	}

	voltage := binary.BigEndian.Uint16(resp[4:6])
	if voltage < 3000 || voltage > 5000 {
		return batteryState{}, fmt.Errorf("implausible battery voltage %d mV", voltage)
	}
	flags := resp[6]

	// Flags byte (from Linux kernel hid-logitech-hidpp.c):
	//   bit 7:   external power present
	//   bits 0-2 (when bit 7 set): 0=charging, 1=full, 2=not charging
	charging := flags&0x80 != 0 && flags&0x07 == 0
	chargeFull := flags&0x80 != 0 && flags&0x07 == 1

	var pct int
	switch {
	case chargeFull:
		pct = 100
	case charging:
		// Heuristic; clamp to avoid negative mV.
		mv := int(voltage) - chargingVoltageOffset
		if mv < 0 {
			mv = 0
		}
		pct = voltageToPercent(mv)
	default:
		pct = voltageToPercent(int(voltage))
	}

	return batteryState{
		voltage:    voltage,
		percent:    pct,
		charging:   charging,
		chargeFull: chargeFull,
	}, nil
}

func getFeatureIndex(dev *hid.Device, devIdx byte, featureID uint16, debug bool) (byte, error) {
	// Use long reports consistently (receiver responds with 0x11).
	msg := make([]byte, longMsgLen)
	msg[0] = reportLong
	msg[1] = devIdx
	msg[2] = 0x00
	msg[3] = swID
	msg[4] = byte(featureID >> 8)
	msg[5] = byte(featureID & 0xFF)

	resp, err := hidppExchange(dev, msg, debug)
	if err != nil {
		return 0, err
	}
	if len(resp) < 5 {
		return 0, fmt.Errorf("short HID++ response (%d bytes)", len(resp))
	}
	if resp[4] == 0 {
		return 0, fmt.Errorf("feature 0x%04x not supported", featureID)
	}
	return resp[4], nil
}

func hidppExchange(dev *hid.Device, msg []byte, debug bool) ([]byte, error) {
	// Drain already-queued packets to reduce chance of matching stale reports.
	drain := make([]byte, longMsgLen)
	for {
		n, _ := dev.ReadWithTimeout(drain, 1*time.Millisecond)
		if n <= 0 {
			break
		}
		if debug {
			fmt.Fprintf(os.Stderr, "drain: %s\n", hexBytes(drain[:n]))
		}
	}

	if debug {
		fmt.Fprintf(os.Stderr, "send:  %s\n", hexBytes(msg))
	}
	if _, err := dev.Write(msg); err != nil {
		return nil, fmt.Errorf("hid write: %w", err)
	}

	buf := make([]byte, longMsgLen)
	for i := 0; i < 20; i++ {
		n, err := dev.ReadWithTimeout(buf, 2*time.Second)
		if err != nil {
			return nil, fmt.Errorf("hid read: %w", err)
		}
		if n < shortMsgLen {
			continue
		}

		// Only accept the same report type we sent. This avoids mixing 0x10/0x11.
		if buf[0] != msg[0] {
			continue
		}

		if debug {
			fmt.Fprintf(os.Stderr, "recv:  %s\n", hexBytes(buf[:n]))
		}

		// Error frame
		if buf[2] == 0xFF && buf[1] == msg[1] && (buf[3]&0x0F) == swID {
			code := byte(0)
			if n > 6 {
				code = buf[6]
			}
			return nil, fmt.Errorf("HID++ error 0x%02x", code)
		}

		// Response match (device index, feature index, swID nibble)
		if buf[1] == msg[1] && buf[2] == msg[2] && (buf[3]&0x0F) == swID {
			out := make([]byte, n)
			copy(out, buf)
			return out, nil
		}
	}

	return nil, fmt.Errorf("no matching HID++ response after retries")
}

func parseU16(s string) (uint16, error) {
	base := 10
	if len(s) > 2 && (s[0:2] == "0x" || s[0:2] == "0X") {
		base = 16
		s = s[2:]
	}
	u, err := strconv.ParseUint(s, base, 16)
	if err != nil {
		return 0, err
	}
	return uint16(u), nil
}

func hexBytes(b []byte) string {
	const hexdigits = "0123456789abcdef"
	out := make([]byte, 0, len(b)*3)
	for i, v := range b {
		if i > 0 {
			out = append(out, ' ')
		}
		out = append(out, hexdigits[v>>4], hexdigits[v&0x0f])
	}
	return string(out)
}

// voltageToPercent maps open-circuit voltage (mV) to battery percentage using
// the Logitech-calibrated discharge curve from the Linux kernel driver
// (hid-logitech-hidpp.c hidpp20_map_battery_capacity).
func voltageToPercent(mV int) int {
	// 100 entries: index 0 = 100%, index 99 = 1%
	dischargeTable := [100]int{
		4186, 4156, 4143, 4133, 4122, 4113, 4103, 4094, 4086, 4075,
		4067, 4059, 4051, 4043, 4035, 4027, 4019, 4011, 4003, 3997,
		3989, 3983, 3976, 3969, 3961, 3955, 3949, 3942, 3935, 3929,
		3922, 3916, 3909, 3902, 3896, 3890, 3883, 3877, 3870, 3865,
		3859, 3853, 3848, 3842, 3837, 3833, 3828, 3824, 3819, 3815,
		3811, 3808, 3804, 3800, 3797, 3793, 3790, 3787, 3784, 3781,
		3778, 3775, 3772, 3770, 3767, 3764, 3762, 3759, 3757, 3754,
		3751, 3748, 3744, 3741, 3737, 3734, 3730, 3726, 3724, 3720,
		3717, 3714, 3710, 3706, 3702, 3697, 3693, 3688, 3683, 3677,
		3671, 3666, 3662, 3658, 3654, 3646, 3633, 3612, 3579, 3537,
	}

	for i, v := range dischargeTable {
		if mV >= v {
			return 100 - i
		}
	}
	return 0
}
