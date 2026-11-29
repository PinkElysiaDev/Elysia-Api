//go:build semanticmeter_bootstrap

package protocol

// Generation builds retain the reflective contract, allowing stale generated
// field references to be excluded while compiling the current model.
func (meter *typedMeter) visitTyped(value any) (bool, bool) { return false, false }

func (meter *typedMeter) measureCoreNode(Node) bool    { return false }
func (meter *typedMeter) measureCoreNodes([]Node) bool { return false }
func (meter *typedMeter) measureCoreTool(Tool) bool    { return false }
func (meter *typedMeter) measureCoreTools([]Tool) bool { return false }

func (meter *typedMeter) visitRegionalTyped(any) bool { return false }
