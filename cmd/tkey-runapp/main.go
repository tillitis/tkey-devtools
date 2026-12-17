// SPDX-FileCopyrightText: 2022 Tillitis AB <tillitis.se>
// SPDX-License-Identifier: BSD-2-Clause

package main

import (
	"bytes"
	// "errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/spf13/pflag"
	"github.com/tillitis/tkeyclient"
	"github.com/tillitis/tkeyutil"
)

// Use when printing err/diag msgs
var le = log.New(os.Stderr, "", 0)

var version string

func main() {
	var fileName, devPath, fileUSS string
	var speed int
	var enterUSS, verbose, helpOnly, forceFullUss, notUsbDevice, noRemoteClose, resetClient, resetFlash bool
	var err error
	var appBin []byte
	pflag.CommandLine.SetOutput(os.Stderr)
	pflag.CommandLine.SortFlags = false
	pflag.StringVar(&devPath, "port", "",
		"Set serial port device `PATH`. If this is not passed, auto-detection will be attempted.")
	pflag.IntVar(&speed, "speed", 0, "Set serial port speed in `BPS` (bits per second).")
	pflag.BoolVar(&enterUSS, "uss", false,
		"Enable typing of a phrase to be hashed as the User Supplied Secret. The USS is loaded onto the TKey along with the app itself and used by the firmware, together with other material, for deriving secrets for the application.")
	pflag.StringVar(&fileUSS, "uss-file", "",
		"Read `FILE` and hash its contents as the USS. Use '-' (dash) to read from stdin. The full contents are hashed unmodified (e.g. newlines are not stripped).")
	pflag.BoolVar(&forceFullUss, "force-full-uss", false, "Force use of 32 byte USS digest.")
	pflag.BoolVar(&notUsbDevice, "not-usb-device", false, "Not a USB device, like a tty to QEMU.")
	pflag.BoolVar(&noRemoteClose, "no-remote-close", false, "Do not expect serial port to disappear when TKey resets.")
	pflag.BoolVar(&resetClient, "reset-client", false, "Send a reset request to wait for a client to load an app.")
	pflag.BoolVar(&resetFlash, "reset-flash", false, "Send a reset request to load the app from flash.")
	pflag.BoolVar(&verbose, "verbose", false, "Enable verbose output.")
	pflag.BoolVar(&helpOnly, "help", false, "Output this help.")
	versionOnly := pflag.BoolP("version", "v", false, "Output version information.")
	pflag.Usage = func() {
		desc := fmt.Sprintf(`Usage: %[1]s [flags...] [FILE]

%[1]s loads an application binary from FILE onto Tillitis TKey
and starts it. Tries a reset if an app is already loaded, and the TKey
supports reset. Use --reset-client or --reset-flash to only send a
reset request and exit.

Exit status code is 0 if the app successfully completes its action. Exit
code is non-zero if anything goes wrong.`, os.Args[0])
		le.Printf("%s\n\n%s", desc,
			pflag.CommandLine.FlagUsagesWrapped(86))
	}
	pflag.Parse()

	if version == "" {
		version = readBuildInfo()
	}

	notice()

	if pflag.NArg() > 0 {
		if pflag.NArg() > 1 {
			le.Printf("Unexpected argument: %s\n\n", strings.Join(pflag.Args()[1:], " "))
			pflag.Usage()
			os.Exit(2)
		}
		fileName = pflag.Args()[0]
	}

	if *versionOnly {
		le.Printf("tkey-runapp %s", version)
		os.Exit(0)
	}

	if helpOnly {
		pflag.Usage()
		os.Exit(0)
	}

	if fileName == "" && !resetClient && !resetFlash {
		le.Printf("Please pass an app binary FILE.\n\n")
		pflag.Usage()
		os.Exit(2)
	}

	if resetClient && resetFlash {
		le.Printf("Can't combine --reset-client and --reset-flash.\n\n")
		pflag.Usage()
		os.Exit(2)
	}

	if !verbose {
		tkeyclient.SilenceLogging()
	}

	if enterUSS && fileUSS != "" {
		le.Printf("Can't combine --uss and --uss-file.\n\n")
		pflag.Usage()
		os.Exit(2)
	}

	if forceFullUss && fileUSS == "" != enterUSS {
		le.Printf("--force-full-uss unusable unless you also specify --uss or --uss-file.\n\n")
		pflag.Usage()
		os.Exit(2)
	}

	if !resetClient && !resetFlash {
		appBin, err = os.ReadFile(fileName)
		if err != nil {
			le.Printf("Failed to read file: %v\n", err)
			os.Exit(1)
		}
		if bytes.HasPrefix(appBin, []byte("\x7fELF")) {
			le.Printf("%s looks like an ELF executable, but a raw binary is expected.\n", fileName)
			os.Exit(1)
		}
	}

	if notUsbDevice && devPath == "" {
		le.Printf("--not-usb-device requires --port to be specified.\n\n")
		pflag.Usage()
		os.Exit(2)
	}

	if devPath == "" {
		devPath, err = tkeyclient.DetectSerialPort(true)
		if err != nil {
			os.Exit(1)
		}
	}

	tk := tkeyclient.New()
	options := []func(*tkeyclient.TillitisKey){}

	if speed != 0 {
		options = append(options, tkeyclient.WithSpeed(speed))
	}

	if forceFullUss {
		options = append(options, tkeyclient.WithFullUss())
	}

	if noRemoteClose {
		options = append(options, tkeyclient.NoRemoteClose())
	}

	if notUsbDevice {
		options = append(options, tkeyclient.NotUSBDevice())
	}

	le.Printf("Connecting to device on serial port %s ...\n", devPath)
	err = tk.Connect(devPath, options...)
	if err != nil {
		le.Printf("Could not open %s: %v\n", devPath, err)
		os.Exit(1)
	}
	exit := func(code int) {
		closeErr := tk.Close()
		if closeErr != nil {
			le.Printf("Close: %v\n", closeErr)
		}
		os.Exit(code)
	}
	handleSignals(func() { exit(1) }, os.Interrupt, syscall.SIGTERM)

	if resetClient || resetFlash {
		if !notUsbDevice && !tk.CanRemoteClose {
			le.Printf("TKey does not support reset, unplug and insert TKey again.\n")
			exit(1)
		}

		var rt tkeyclient.ResetType
		var name string
		if resetFlash {
			rt = tkeyclient.RstTypeStartFlash0
			name = "flash"
		} else {
			rt = tkeyclient.RstTypeStartClient
			name = "client"
		}
		nextAppData := tkeyclient.NewNextAppDataFromSlice([]byte{0})

		le.Printf("Sending reset (%s) ...\n", name)
		err = tk.Reset(rt, nextAppData)
		if err != nil {
			le.Printf("Reset failed: %v\n", err)
			exit(1)
		}

		err = tk.WaitClosed()
		if err != nil {
			le.Printf("Failed waiting for port close: %v\n", err)
			exit(1)
		}

		exit(0)
	}

	isFirmware, err := tk.FirmwareActive()
	if err != nil {
		le.Printf("Firmware probe failed: %v\n", err)
		le.Printf("Cannot communicate with TKey, is the port correct?\n")
		exit(1)
	}

	if !isFirmware {
		if !notUsbDevice && !tk.CanRemoteClose {
			le.Printf("TKey does not support reset, unplug and insert TKey again.\n")
			exit(1)
		}

		le.Printf("Not in firmware mode, trying to reset ...\n")
		nextAppData := tkeyclient.NewNextAppDataFromSlice([]byte{0})
		err = tk.Reset(tkeyclient.RstTypeStartClient, nextAppData)
		if err != nil {
			le.Printf("Reset failed: %v\n", err)
			exit(1)
		}

		err = reconnect(tk)
		if err != nil {
			le.Printf("Failed to reconnect: %v\n", err)
			exit(1)
		}
	}

	nameVer, err := tk.GetNameVersion()
	if err != nil {
		le.Printf("GetNameVersion failed: %v\n", err)
		le.Printf("Cannot communicate with TKey, is the port correct?\n")
		exit(1)
	}

	le.Printf("Firmware name0:'%s' name1:'%s' version:%d plat ver: %d\n",
		nameVer.Name0, nameVer.Name1, nameVer.Version, nameVer.PlatformVersion)
	udi, err := tk.GetUDI()
	if err != nil {
		le.Printf("GetUDI failed: %v\n", err)
		exit(1)
	}

	fmt.Printf("UDI: %v\n", udi)

	var secret []byte
	if enterUSS {
		secret, err = tkeyutil.InputUSS()
		if err != nil {
			le.Printf("Failed to get USS: %v\n", err)
			exit(1)
		}
	} else if fileUSS != "" {
		secret, err = tkeyutil.ReadUSS(fileUSS)
		if err != nil {
			le.Printf("Failed to read uss-file %s: %v\n", fileUSS, err)
			exit(1)
		}
	}

	le.Printf("Loading app from %v onto device\n", fileName)

	err = tk.LoadApp(appBin, secret)
	if err != nil {
		le.Printf("LoadApp failed: %v\n", err)
		exit(1)
	}

	exit(0)
}

func reconnect(tk *tkeyclient.TillitisKey) error {
	err := tk.WaitClosed()
	if err != nil {
		return fmt.Errorf("waiting for port close: %w", err)
	}

	err = tk.Reconnect()
	if err != nil {
		return fmt.Errorf("couldn't reconnect: %w", err)
	}

	return nil
}

func notice() {
	fmt.Printf("--------------------------------------------------------------------------------\n")
	fmt.Printf("tkey-runapp %v\n", version)
	fmt.Printf(`
NOTE: Version v0.0.1 had a vulnerability. Your keys might have
changed! Read more in the release notes RELEASE.md at
https://github.com/tillitis/tkey-devtools/
`)
	fmt.Printf("--------------------------------------------------------------------------------\n\n")
}

func handleSignals(action func(), sig ...os.Signal) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, sig...)
	go func() {
		for {
			<-ch
			action()
		}
	}()
}

func readBuildInfo() string {
	var v string

	if info, ok := debug.ReadBuildInfo(); ok {
		sb := strings.Builder{}
		sb.WriteString("devel")
		for _, setting := range info.Settings {
			if strings.HasPrefix(setting.Key, "vcs") {
				sb.WriteString(fmt.Sprintf(" %s=%s", setting.Key, setting.Value))
			}
		}
		v = sb.String()
	}
	return v
}
