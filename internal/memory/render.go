package memory

// WakeupHeader titles the fenced part of the wake-up block.
const WakeupHeader = wakeupHeader

// PackLine is one memory as a packed block shows it, with its trust and pin
// marks. For surfaces that list memories outside RecallPack.
func PackLine(m Memory) string { return packLine(m, false) }
