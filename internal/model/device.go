package model

import "fmt"

func consoleDevice(unit uint16, end string) string { return fmt.Sprintf("/dev/nmdm%d%s", unit, end) }
