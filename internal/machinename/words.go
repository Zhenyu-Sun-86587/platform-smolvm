package machinename

var machineAdjectives = [...]string{"amber", "brisk", "calm", "coral", "golden", "misty", "quiet", "silver"}
var machineNouns = [...]string{"aspen", "brook", "cedar", "fjord", "harbor", "meadow", "ridge", "willow"}

func Pair(seed [32]byte, offset int) string {
	adjective := (int(seed[0]) + offset/len(machineNouns)) % len(machineAdjectives)
	noun := (int(seed[1]) + offset) % len(machineNouns)
	return machineAdjectives[adjective] + "-" + machineNouns[noun]
}

const Count = len(machineAdjectives) * len(machineNouns)
