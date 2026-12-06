package bluetooth

import (
	"io"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/godbus/dbus"
)

// captureStdout runs fn with os.Stdout redirected and returns what it printed.
// The agent logs with fmt.Print*, and the service's stdout is the journal.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	defer func() { os.Stdout = old }()
	fn()
	w.Close()
	os.Stdout = old
	return <-done
}

// One-time pairing PINs and passkeys used to be printed to the journal in
// full. The agent may say that one was requested or displayed, never what it
// was.
func TestDefaultAgentNeverLogsPairingSecrets(t *testing.T) {
	const pin = "918273"
	a := &DefaultAgent{pincode: pin}
	dev := dbus.ObjectPath("/org/bluez/hci0/dev_00_11_22_33_44_55")
	var gotPin string
	var gotPasskey uint32
	out := captureStdout(t, func() {
		gotPin, _ = a.RequestPinCode(dev)
		_ = a.DisplayPinCode(dev, "482913")
		_ = a.DisplayPasskey(dev, 654321, 0)
		_ = a.RequestConfirmation(dev, 777123)
		gotPasskey, _ = a.RequestPasskey(dev)
	})
	if gotPin != pin {
		t.Fatalf("RequestPinCode returned %q, want the configured PIN", gotPin)
	}
	if out == "" {
		t.Fatal("nothing was logged: the test is not capturing the agent's output")
	}
	secrets := []string{pin, "482913", "654321", "777123"}
	if gotPasskey >= 100000 { // a short random value could collide with ordinary text
		secrets = append(secrets, strconv.FormatUint(uint64(gotPasskey), 10))
	}
	for _, s := range secrets {
		if strings.Contains(out, s) {
			t.Errorf("pairing secret %q appeared in the log:\n%s", s, out)
		}
	}
	for _, want := range []string{"display pincode", "display passkey", "request confirmation"} {
		if !strings.Contains(out, want) {
			t.Errorf("the log no longer says %q happened:\n%s", want, out)
		}
	}
}
