package muse

import (
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

// setRepeatedHeaders appends nested Header messages to a repeated field.
func setRepeatedHeaders(parent *dynamicMessage, listName string, headers [][2]string) error {
	if len(headers) == 0 {
		return nil
	}
	fd := parent.field(listName)
	headerMsg := parent.msg.NewField(fd).Message().New().Interface()
	_ = headerMsg
	headerFD := fd.Message()
	list := parent.msg.Mutable(fd).List()
	for _, kv := range headers {
		h := dynamicpb.NewMessage(headerFD)
		hfd := h.Descriptor().Fields()
		if k := hfd.ByName(protoreflect.Name("key")); k != nil {
			h.Set(k, protoreflect.ValueOfString(kv[0]))
		}
		if v := hfd.ByName(protoreflect.Name("value")); v != nil {
			h.Set(v, protoreflect.ValueOfString(kv[1]))
		}
		list.Append(protoreflect.ValueOfMessage(h))
	}
	return nil
}
