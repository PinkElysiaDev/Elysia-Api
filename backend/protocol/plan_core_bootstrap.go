//go:build coreplan_bootstrap

package protocol

import "reflect"

func coreFieldIDForKey(string) coreFieldID                            { panic("coreplan generation") }
func writeSlotRequest(*vmTape, vmVal, *Request, *valueReader) error   { panic("coreplan generation") }
func writeSlotResponse(*vmTape, vmVal, *Response, *valueReader) error { panic("coreplan generation") }
func writeSlotEvent(*vmTape, vmVal, *Event, *valueReader) error       { panic("coreplan generation") }
func readSlotRequestPointer(*Request, coreSlotPath, coreReadContext) (vmVal, error) {
	panic("coreplan generation")
}
func readSlotResponsePointer(*Response, coreSlotPath, coreReadContext) (vmVal, error) {
	panic("coreplan generation")
}
func readSlotEventPointer(*Event, coreSlotPath, coreReadContext) (vmVal, error) {
	panic("coreplan generation")
}
func readSlotNode(*Node, coreSlotPath, coreReadContext) (vmVal, error) { panic("coreplan generation") }
func readSlotTool(*Tool, coreSlotPath, coreReadContext) (vmVal, error) { panic("coreplan generation") }
func readSlotResponseMetadata(*ResponseMetadata, coreSlotPath, coreReadContext) (vmVal, error) {
	panic("coreplan generation")
}
func (coreReadContext) readTool(Tool, []string) (JSONOutput, error)    { panic("coreplan generation") }
func (coreReadContext) readToolSlice([]Tool, []string) (JSONOutput, error) {
	panic("coreplan generation")
}

func cloneCoreUsagePointer(*Usage) *Usage                 { panic("coreplan generation") }
func cloneCoreNode(Node) Node                             { panic("coreplan generation") }
func cloneCoreSemantic(any) reflect.Value                 { panic("coreplan generation") }
func normalizeCoreSemantic(reflect.Value, *semanticCache) { panic("coreplan generation") }

func cloneCoreControlStatePointer(*ControlState) *ControlState { panic("coreplan generation") }
func cloneCoreClientOutputPointer(*ClientOutput) *ClientOutput { panic("coreplan generation") }
func cloneCoreEvent(Event) Event                               { panic("coreplan generation") }
func cloneCoreIntPointer(*int) *int                            { panic("coreplan generation") }
func cloneCoreMediaPointer(*Media) *Media                      { panic("coreplan generation") }
func cloneCoreNativePointer(*Native) *Native                   { panic("coreplan generation") }
func cloneCoreNodePointer(*Node) *Node                         { panic("coreplan generation") }
func cloneCoreRequest(Request) Request                         { panic("coreplan generation") }
func cloneCoreRequestPointer(*Request) *Request                { panic("coreplan generation") }
func cloneCoreResponse(Response) Response                      { panic("coreplan generation") }
func cloneCoreResponseMetadataSlice([]ResponseMetadata) []ResponseMetadata {
	panic("coreplan generation")
}
func cloneCoreResponsePointer(*Response) *Response { panic("coreplan generation") }

func normalizeCoreControlStatePointer(**ControlState, *semanticCache) { panic("coreplan generation") }
func normalizeCoreEvent(*Event, *semanticCache)                       { panic("coreplan generation") }
func normalizeCoreEventType(*EventType, *semanticCache)               { panic("coreplan generation") }
func normalizeCoreIdentity(*Identity, *semanticCache)                 { panic("coreplan generation") }
func normalizeCoreMediaPointer(**Media, *semanticCache)               { panic("coreplan generation") }
func normalizeCoreNativePointer(**Native, *semanticCache)             { panic("coreplan generation") }
func normalizeCoreNodePointer(**Node, *semanticCache)                 { panic("coreplan generation") }
func normalizeCoreRequestPointer(**Request, *semanticCache)           { panic("coreplan generation") }
func normalizeCoreRequest(*Request, *semanticCache)                   { panic("coreplan generation") }
func normalizeCoreResponseMetadataSlice(*[]ResponseMetadata, *semanticCache) {
	panic("coreplan generation")
}
func normalizeCoreResponsePointer(**Response, *semanticCache) { panic("coreplan generation") }
func normalizeCoreResponse(*Response, *semanticCache)        { panic("coreplan generation") }
func normalizeCoreString(*string, *semanticCache)             { panic("coreplan generation") }
func normalizeCoreStringSlice(*[]string, *semanticCache)      { panic("coreplan generation") }
func normalizeCoreUsagePointer(**Usage, *semanticCache)       { panic("coreplan generation") }

// Generation excludes stale direct field references before importing the model.
// These entrypoints are never executed by the generator or a production build.
func coreRequestFieldIndex(string) uint8 { panic("coreplan generation") }
func readCoreRequestField(*Request, uint8, []string, *semanticCache) (JSONOutput, error) {
	panic("coreplan generation")
}

func regionalRequestMask(Request) uint64   { panic("coreplan generation") }
func regionalResponseMask(Response) uint64 { panic("coreplan generation") }
func regionalNodeMask(Node) uint64         { panic("coreplan generation") }
func regionalEventMask(Event) uint64       { panic("coreplan generation") }
func (coreReadContext) readRequestField(*Request, uint8, []string) (JSONOutput, error) {
	panic("coreplan generation")
}
func readCoreObject(Object, []string, *semanticCache) (JSONOutput, error) {
	panic("coreplan generation")
}
func decodeCoreRequestOutput(JSONOutput) (*Request, error) { panic("coreplan generation") }
func decodeCoreRequestOutputWithin(JSONOutput, *valueReader) (*Request, error) {
	panic("coreplan generation")
}
func decodeCoreResponseOutputWithin(JSONOutput, *valueReader) (*Response, error) {
	panic("coreplan generation")
}
func decodeCoreEventOutputWithin(JSONOutput, *valueReader) (*Event, error) {
	panic("coreplan generation")
}
func decodeCoreResponseOutput(JSONOutput) (*Response, error) { panic("coreplan generation") }
func decodeCoreEventOutput(JSONOutput) (*Event, error)       { panic("coreplan generation") }
func decodeCoreEventsOutput(JSONOutput) ([]Event, error)     { panic("coreplan generation") }
func readCoreRequestOutput(*Request, []string, *semanticCache) (JSONOutput, error) {
	panic("coreplan generation")
}
func readCoreResponseOutput(*Response, []string, *semanticCache) (JSONOutput, error) {
	panic("coreplan generation")
}
func readCoreEventOutput(*Event, []string, *semanticCache) (JSONOutput, error) {
	panic("coreplan generation")
}
func readCoreEventsOutput([]Event, []string, *semanticCache) (JSONOutput, error) {
	panic("coreplan generation")
}
func readCoreCacheIntent(CacheIntent, []string, *semanticCache) (JSONOutput, error) {
	panic("coreplan generation")
}
func readCoreNode(Node, []string, *semanticCache) (JSONOutput, error) { panic("coreplan generation") }
func readCoreTool(Tool, []string, *semanticCache) (JSONOutput, error) { panic("coreplan generation") }
func readCoreProvenance(Provenance, []string, *semanticCache) (JSONOutput, error) {
	panic("coreplan generation")
}
func readCoreRequest(Request, []string, *semanticCache) (JSONOutput, error) {
	panic("coreplan generation")
}
func readCoreClientOutput(ClientOutput, []string, *semanticCache) (JSONOutput, error) {
	panic("coreplan generation")
}
func readCoreUsage(Usage, []string, *semanticCache) (JSONOutput, error) { panic("coreplan generation") }
func writeCoreReasoningIntentPointer(JSONOutput, **ReasoningIntent, *valueReader) error {
	panic("coreplan generation")
}
func writeCoreUsagePointer(JSONOutput, **Usage, *valueReader) error { panic("coreplan generation") }
func isCoreRequestPointerObjectPath([]string) bool                  { panic("coreplan generation") }
func selectCoreRequestPointerObject(*Request, []string) (Object, bool, error) {
	panic("coreplan generation")
}
func writeCoreCacheIntentField(jsonOutputField, *CacheIntent, *valueReader) error {
	panic("coreplan generation")
}
func writeCoreEvent(JSONOutput, *Event, *valueReader) error           { panic("coreplan generation") }
func writeCoreNative(JSONOutput, *Native, *valueReader) error         { panic("coreplan generation") }
func writeCoreProvenance(JSONOutput, *Provenance, *valueReader) error { panic("coreplan generation") }
func readCoreResponseMetadata(ResponseMetadata, []string, *semanticCache) (JSONOutput, error) {
	panic("coreplan generation")
}
func writeCoreCounter(JSONOutput, *Counter, *valueReader) error         { panic("coreplan generation") }
func writeCoreCounterPointer(JSONOutput, **Counter, *valueReader) error { panic("coreplan generation") }
func writeCoreBool(JSONOutput, *bool, *valueReader) error               { panic("coreplan generation") }
func writeCoreBoolPointer(JSONOutput, **bool, *valueReader) error       { panic("coreplan generation") }
func writeCoreResponsesStorageIntentPointer(JSONOutput, **ResponsesStorageIntent, *valueReader) error {
	panic("coreplan generation")
}

func (coreReadContext) readResponsePointer(*Response, []string) (JSONOutput, error) {
	panic("coreplan generation")
}
func (coreReadContext) readNode(Node, []string) (JSONOutput, error) { panic("coreplan generation") }
func (coreReadContext) readNodeSlice([]Node, []string) (JSONOutput, error) {
	panic("coreplan generation")
}
func writeCoreRequestField(jsonOutputField, *Request, *valueReader) error {
	panic("coreplan generation")
}
func writeCoreResponseField(jsonOutputField, *Response, *valueReader) error {
	panic("coreplan generation")
}
func (coreReadContext) readValue(Value, []string) (JSONOutput, error) { panic("coreplan generation") }
func writeCoreNode(JSONOutput, *Node, *valueReader) error             { panic("coreplan generation") }

func (coreReadContext) readControlStatePointer(*ControlState, []string) (JSONOutput, error) {
	panic("coreplan generation")
}
func (coreReadContext) readIdentity(Identity, []string) (JSONOutput, error) {
	panic("coreplan generation")
}
func (coreReadContext) readNodePointer(*Node, []string) (JSONOutput, error) {
	panic("coreplan generation")
}
func (coreReadContext) readRequestPointer(*Request, []string) (JSONOutput, error) {
	panic("coreplan generation")
}
func (coreReadContext) readMediaPointer(*Media, []string) (JSONOutput, error) {
	panic("coreplan generation")
}
func (coreReadContext) readResponseMetadataSlice([]ResponseMetadata, []string) (JSONOutput, error) {
	panic("coreplan generation")
}
func (coreReadContext) readIntPointer(*int, []string) (JSONOutput, error) {
	panic("coreplan generation")
}
func (coreReadContext) readUsagePointer(*Usage, []string) (JSONOutput, error) {
	panic("coreplan generation")
}
func (coreReadContext) readNativePointer(*Native, []string) (JSONOutput, error) {
	panic("coreplan generation")
}
func (coreReadContext) readStringSlice([]string, []string) (JSONOutput, error) {
	panic("coreplan generation")
}

func writeCoreControlStatePointer(JSONOutput, **ControlState, *valueReader) error {
	panic("coreplan generation")
}
func writeCoreEventType(JSONOutput, *EventType, *valueReader) error { panic("coreplan generation") }
func writeCoreIdentity(JSONOutput, *Identity, *valueReader) error   { panic("coreplan generation") }
func writeCoreInt(JSONOutput, *int, *valueReader) error             { panic("coreplan generation") }
func writeCoreIntPointer(JSONOutput, **int, *valueReader) error     { panic("coreplan generation") }
func writeCoreMediaPointer(JSONOutput, **Media, *valueReader) error {
	panic("coreplan generation")
}
func writeCoreNativePointer(JSONOutput, **Native, *valueReader) error {
	panic("coreplan generation")
}
func writeCoreNodeField(jsonOutputField, *Node, *valueReader) error { panic("coreplan generation") }
func writeCoreNodePointer(JSONOutput, **Node, *valueReader) error   { panic("coreplan generation") }
func writeCoreObject(JSONOutput, *Object, *valueReader) error       { panic("coreplan generation") }
func writeCoreRequestPointer(JSONOutput, **Request, *valueReader) error {
	panic("coreplan generation")
}
func writeCoreResponseMetadataSlice(JSONOutput, *[]ResponseMetadata, *valueReader) error {
	panic("coreplan generation")
}
func writeCoreResponsePointer(JSONOutput, **Response, *valueReader) error {
	panic("coreplan generation")
}
func writeCoreString(JSONOutput, *string, *valueReader) error { panic("coreplan generation") }
func writeCoreStringSlice(JSONOutput, *[]string, *valueReader) error {
	panic("coreplan generation")
}
func writeCoreUsageField(jsonOutputField, *Usage, *valueReader) error {
	panic("coreplan generation")
}
func writeCoreValue(JSONOutput, *Value, *valueReader) error { panic("coreplan generation") }
