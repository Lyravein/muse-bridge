package muse

import (
	"embed"
	"encoding/json"
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/descriptorpb"
	"google.golang.org/protobuf/types/dynamicpb"
)

//go:embed assets/desc0.bin assets/desc1.bin assets/routes.json
var assetsFS embed.FS

// Route is one entry of the muse.ai internal route table.
type Route struct {
	Method           string `json:"method"`
	HTTP             string `json:"http"`
	Path             string `json:"path"`
	Service          string `json:"service"`
	RequestBody      string `json:"requestBody"`
	RequestTimeoutMs int    `json:"requestTimeoutMs"`
}

// ServiceType maps a routes.json service name to its envelope enum value.
var ServiceType = map[string]int32{
	"daemon":     0,
	"sentinel":   1,
	"vault":      2,
	"authd":      3,
	"ssh_access": 4,
	"yolk":       5,
}

// messageNames are the dynamic protobuf types resolved from the embedded
// descriptors at LoadCodec time.
var messageNames = []string{
	"ingress_rev_proxy.NoiseTransportFrame",
	"hatch.noise.ServiceRequest",
	"hatch.noise.ServiceResponse",
	"hatch.noise.ServiceFrame",
	"hatch.noise.ApplicationRequest",
	"hatch.noise.ApplicationResponse",
}

// Codec resolves the embedded protocol descriptors into dynamic protobuf
// message types and indexes the embedded route table by method name.
type Codec struct {
	routes     map[string]Route
	noiseFrame *dynamicpb.Message
	messages   map[string]*dynamicpb.Message
}

// LoadCodec parses the embedded desc0.bin/desc1.bin FileDescriptorProtos and
// routes.json into a usable Codec. It never touches the network.
func LoadCodec() (*Codec, error) {
	fds := &descriptorpb.FileDescriptorSet{
		File: []*descriptorpb.FileDescriptorProto{
			loadFileDescriptorProto("assets/desc0.bin"),
			loadFileDescriptorProto("assets/desc1.bin"),
		},
	}
	files, err := protodesc.NewFiles(fds)
	if err != nil {
		return nil, fmt.Errorf("muse: build descriptor files: %w", err)
	}

	c := &Codec{routes: map[string]Route{}, messages: map[string]*dynamicpb.Message{}}
	files.RangeFiles(func(fd protoreflect.FileDescriptor) bool {
		walkMessages(c, fd.Messages())
		return true
	})
	if !c.loadedEnough() {
		return nil, fmt.Errorf("muse: descriptors missing required messages")
	}
	c.noiseFrame = c.messages["ingress_rev_proxy.NoiseTransportFrame"]

	raw, err := assetsFS.ReadFile("assets/routes.json")
	if err != nil {
		return nil, fmt.Errorf("muse: read routes.json: %w", err)
	}
	var routes []Route
	if err := json.Unmarshal(raw, &routes); err != nil {
		return nil, fmt.Errorf("muse: parse routes.json: %w", err)
	}
	for _, r := range routes {
		c.routes[r.Method] = r
	}
	if _, ok := c.routes["chat.stream"]; !ok {
		return nil, fmt.Errorf("muse: routes.json missing chat.stream")
	}
	return c, nil
}

func walkMessages(c *Codec, msgs protoreflect.MessageDescriptors) {
	for i := 0; i < msgs.Len(); i++ {
		md := msgs.Get(i)
		c.messages[string(md.FullName())] = dynamicpb.NewMessage(md)
		walkMessages(c, md.Messages())
	}
}

func (c *Codec) loadedEnough() bool {
	for _, name := range messageNames {
		if _, ok := c.messages[name]; !ok {
			return false
		}
	}
	return true
}

func loadFileDescriptorProto(name string) *descriptorpb.FileDescriptorProto {
	raw, err := assetsFS.ReadFile(name)
	if err != nil {
		panic(fmt.Sprintf("muse: embedded asset %s unreadable: %v", name, err))
	}
	fdp := &descriptorpb.FileDescriptorProto{}
	if err := proto.Unmarshal(raw, fdp); err != nil {
		panic(fmt.Sprintf("muse: parse %s: %v", name, err))
	}
	return fdp
}

// LookupRoute returns the route table entry for an API method name.
func (c *Codec) LookupRoute(method string) (Route, bool) {
	r, ok := c.routes[method]
	return r, ok
}

// RouteServiceID returns the hatch.noise.ServiceType enum value for a route.
func (c *Codec) RouteServiceID(r Route) int32 {
	if id, ok := ServiceType[r.Service]; ok {
		return id
	}
	return ServiceType["daemon"]
}

// newMessage instantiates a fresh dynamic message by fully qualified name.
func (c *Codec) newMessage(name string) (*dynamicMessage, error) {
	proto, ok := c.messages[name]
	if !ok {
		return nil, fmt.Errorf("muse: unknown message %s", name)
	}
	// Allocate a fresh message per call: the resolved type is a shared
	// prototype and concurrent encodes would otherwise race on its fields.
	return &dynamicMessage{msg: dynamicpb.NewMessage(proto.Descriptor())}, nil
}

// dynamicMessage wraps dynamicpb.Message with typed field helpers so callers
// never touch protoreflect directly.
type dynamicMessage struct {
	msg *dynamicpb.Message
}

func (d *dynamicMessage) Marshal() ([]byte, error) {
	b, err := proto.Marshal(d.msg)
	if err != nil {
		return nil, fmt.Errorf("muse: marshal %s: %w", d.msg.Descriptor().FullName(), err)
	}
	return b, nil
}

func (d *dynamicMessage) Unmarshal(b []byte) error {
	if err := proto.Unmarshal(b, d.msg); err != nil {
		return fmt.Errorf("muse: unmarshal %s: %w", d.msg.Descriptor().FullName(), err)
	}
	return nil
}
