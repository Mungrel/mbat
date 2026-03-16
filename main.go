package main

import (
	"encoding/binary"
	"fmt"
	"os"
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

	bat, connLabel, err := pollBattery()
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

func pollBattery() (batteryState, string, error) {
	if err := hid.Init(); err != nil {
		return batteryState{}, "", fmt.Errorf("init hidapi: %w", err)
	}
	defer hid.Exit()

	for _, conn := range connections {
		for _, path := range findHIDPPPaths(conn.pid) {
			dev, err := hid.OpenPath(path)
			if err != nil {
				continue
			}

			bat, err := readBattery(dev, conn.devIdx)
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

func findHIDPPPaths(pid uint16) []string {
	var paths []string
	hid.Enumerate(logitechVID, pid, func(info *hid.DeviceInfo) error {
		if info.UsagePage == vendorUsagePage {
			paths = append(paths, info.Path)
		}
		return nil
	})
	return paths
}

func readBattery(dev *hid.Device, devIdx byte) (batteryState, error) {
	featureIdx, err := getFeatureIndex(dev, devIdx, featureBatteryVoltage)
	if err != nil {
		return batteryState{}, fmt.Errorf("battery voltage feature: %w", err)
	}

	msg := make([]byte, shortMsgLen)
	msg[0] = reportShort
	msg[1] = devIdx
	msg[2] = featureIdx
	msg[3] = swID

	resp, err := hidppExchange(dev, msg)
	if err != nil {
		return batteryState{}, err
	}

	voltage := binary.BigEndian.Uint16(resp[4:6])
	flags := resp[6]

	// Flags byte (from Linux kernel hid-logitech-hidpp.c):
	//   bit 7:   external power present
	//   bits 0-2 (when bit 7 set): 0=charging, 1=full, 2=not charging
	//   bit 3:   fast charge
	//   bit 4:   trickle charge
	//   bit 5:   critical level
	charging := flags&0x80 != 0 && flags&0x07 == 0
	chargeFull := flags&0x80 != 0 && flags&0x07 == 1

	var pct int
	switch {
	case chargeFull:
		pct = 100
	case charging:
		pct = voltageToPercent(int(voltage) - chargingVoltageOffset)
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

func getFeatureIndex(dev *hid.Device, devIdx byte, featureID uint16) (byte, error) {
	msg := make([]byte, shortMsgLen)
	msg[0] = reportShort
	msg[1] = devIdx
	msg[2] = 0x00
	msg[3] = swID
	msg[4] = byte(featureID >> 8)
	msg[5] = byte(featureID & 0xFF)

	resp, err := hidppExchange(dev, msg)
	if err != nil {
		return 0, err
	}
	if resp[4] == 0 {
		return 0, fmt.Errorf("feature 0x%04x not supported", featureID)
	}
	return resp[4], nil
}

func hidppExchange(dev *hid.Device, msg []byte) ([]byte, error) {
	if _, err := dev.Write(msg); err != nil {
		return nil, fmt.Errorf("hid write: %w", err)
	}

	buf := make([]byte, longMsgLen)
	for range 10 {
		n, err := dev.ReadWithTimeout(buf, 2*time.Second)
		if err != nil {
			return nil, fmt.Errorf("hid read: %w", err)
		}
		if n < shortMsgLen {
			continue
		}

		rid := buf[0]
		if rid != reportShort && rid != reportLong {
			continue
		}

		if buf[2] == 0xFF && buf[1] == msg[1] && (buf[3]&0x0F) == swID {
			code := byte(0)
			if n > 6 {
				code = buf[6]
			}
			return nil, fmt.Errorf("HID++ error 0x%02x", code)
		}

		if buf[1] == msg[1] && buf[2] == msg[2] && (buf[3]&0x0F) == swID {
			out := make([]byte, n)
			copy(out, buf)
			return out, nil
		}
	}
	return nil, fmt.Errorf("no matching HID++ response after retries")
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
