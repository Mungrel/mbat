# mbat

Logitech G703 mouse battery reader via HID++.

## Usage

```
mbat            # print battery status
mbat --list     # list Logitech HID devices
```

## Deploy

Build and install to your `$GOPATH/bin` (or `$HOME/go/bin` by default):

```
go install .
```

Make sure `$GOPATH/bin` is on your `PATH`.

### Prerequisites

Requires [HIDAPI](https://github.com/libusb/hidapi). On macOS:

```
brew install hidapi
```
