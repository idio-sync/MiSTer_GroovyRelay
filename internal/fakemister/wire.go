package fakemister

import "github.com/idio-sync/MiSTer_GroovyRelay/internal/groovyrecv"

// The wire parsing, payload reassembly and field decoding live in groovyrecv,
// where the real receiver uses them too. These aliases keep the harness API in
// one package for the tests that drive it.
type (
	InitPayload      = groovyrecv.InitPayload
	SwitchresPayload = groovyrecv.SwitchresPayload
	AudioHeader      = groovyrecv.AudioHeader
	AudioPayload     = groovyrecv.AudioPayload
	BlitHeader       = groovyrecv.BlitHeader
	Command          = groovyrecv.Command
	FieldEvent       = groovyrecv.FieldEvent
	FieldDecoder     = groovyrecv.FieldDecoder
	Reassembler      = groovyrecv.Reassembler
)

// ParseCommand decodes a single command datagram; see groovyrecv.ParseCommand.
func ParseCommand(pkt []byte) (Command, error) { return groovyrecv.ParseCommand(pkt) }

// NewFieldDecoder returns a fresh decoder with no previous-field history.
func NewFieldDecoder() *FieldDecoder { return groovyrecv.NewFieldDecoder() }

// NewReassembler returns a Reassembler that expects exactly expectedSize bytes.
func NewReassembler(expectedSize uint32) *Reassembler {
	return groovyrecv.NewReassembler(expectedSize)
}
