package muse

import (
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

// SetField sets a scalar or bytes field by name.
func (d *dynamicMessage) SetField(name string, value any) error {
	fd := d.field(name)
	var v protoreflect.Value
	switch val := value.(type) {
	case string:
		v = protoreflect.ValueOfString(val)
	case []byte:
		v = protoreflect.ValueOfBytes(append([]byte(nil), val...))
	case bool:
		v = protoreflect.ValueOfBool(val)
	case int:
		v = protoreflect.ValueOfInt64(int64(val))
	case int32:
		v = protoreflect.ValueOfInt32(val)
	case int64:
		v = protoreflect.ValueOfInt64(val)
	case uint32:
		v = protoreflect.ValueOfUint32(val)
	case uint64:
		v = protoreflect.ValueOfUint64(val)
	default:
		return fmt.Errorf("muse: unsupported field type for %s.%s", d.msg.Descriptor().FullName(), name)
	}
	d.msg.Set(fd, v)
	return nil
}

// SetMessageField attaches an already-built nested message.
func (d *dynamicMessage) SetMessageField(name string, nested *dynamicMessage) error {
	fd := d.field(name)
	d.msg.Set(fd, protoreflect.ValueOfMessage(nested.msg))
	return nil
}

// Int64Field reads an int64 scalar, or 0 when unset.
func (d *dynamicMessage) Int64Field(name string) int64 {
	fd, ok := d.optionalField(name)
	if !ok {
		return 0
	}
	switch v := d.msg.Get(fd).Interface().(type) {
	case int32:
		return int64(v)
	case int64:
		return v
	default:
		return 0
	}
}

// Uint64Field reads a uint32 or uint64 scalar, or 0 when unset.
func (d *dynamicMessage) Uint64Field(name string) uint64 {
	fd, ok := d.optionalField(name)
	if !ok {
		return 0
	}
	switch v := d.msg.Get(fd).Interface().(type) {
	case uint32:
		return uint64(v)
	case uint64:
		return v
	default:
		return 0
	}
}

// Int32Field reads an int32 scalar, or 0 when unset.
func (d *dynamicMessage) Int32Field(name string) int32 {
	return int32(d.Int64Field(name))
}

// BoolField reads a bool scalar, or false when unset.
func (d *dynamicMessage) BoolField(name string) bool {
	fd, ok := d.optionalField(name)
	if !ok {
		return false
	}
	return d.msg.Get(fd).Bool()
}

// BytesField reads a bytes scalar, or nil when unset.
func (d *dynamicMessage) BytesField(name string) []byte {
	fd, ok := d.optionalField(name)
	if !ok {
		return nil
	}
	return append([]byte(nil), d.msg.Get(fd).Bytes()...)
}

// StringField reads a string scalar, or "" when unset.
func (d *dynamicMessage) StringField(name string) string {
	fd, ok := d.optionalField(name)
	if !ok {
		return ""
	}
	return d.msg.Get(fd).String()
}

// MessageField returns the nested message for a singular message field, or
// nil when unset.
func (d *dynamicMessage) MessageField(name string) *dynamicMessage {
	fd, ok := d.optionalField(name)
	if !ok || fd.Kind() != protoreflect.MessageKind || !d.msg.Has(fd) {
		return nil
	}
	m := d.msg.Get(fd).Message()
	return &dynamicMessage{msg: m.Interface().(*dynamicpb.Message)}
}

// StringFieldPairs reads a repeated nested message as key/value pairs via
// the given key and value field names, in declaration order.
func (d *dynamicMessage) StringFieldPairs(listName, keyField, valueField string) [][2]string {
	fd, ok := d.optionalField(listName)
	if !ok || !d.msg.Has(fd) {
		return nil
	}
	list := d.msg.Get(fd).List()
	out := make([][2]string, 0, list.Len())
	for i := 0; i < list.Len(); i++ {
		m := list.Get(i).Message()
		out = append(out, [2]string{
			scalarString(m, keyField),
			scalarString(m, valueField),
		})
	}
	return out
}

func scalarString(m protoreflect.Message, name string) string {
	fd := m.Descriptor().Fields().ByName(protoreflect.Name(name))
	if fd == nil || !m.Has(fd) {
		return ""
	}
	return m.Get(fd).String()
}

func (d *dynamicMessage) field(name string) protoreflect.FieldDescriptor {
	fd := d.msg.Descriptor().Fields().ByName(protoreflect.Name(name))
	if fd == nil {
		panic(fmt.Sprintf("muse: %s has no field %s", d.msg.Descriptor().FullName(), name))
	}
	return fd
}

func (d *dynamicMessage) optionalField(name string) (protoreflect.FieldDescriptor, bool) {
	fd := d.msg.Descriptor().Fields().ByName(protoreflect.Name(name))
	return fd, fd != nil
}

var _ = proto.Marshal
