package muse

import (
	"fmt"

	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

// SetField sets a scalar, bytes, or enum field by name. The value is coerced
// to the descriptor's kind so callers can pass plain Go scalars.
func (d *dynamicMessage) SetField(name string, value any) error {
	fd := d.field(name)
	v, err := coerceValue(fd, value)
	if err != nil {
		return fmt.Errorf("muse: %s.%s: %w", d.msg.Descriptor().FullName(), name, err)
	}
	d.msg.Set(fd, v)
	return nil
}

func coerceValue(fd protoreflect.FieldDescriptor, value any) (protoreflect.Value, error) {
	switch fd.Kind() {
	case protoreflect.StringKind:
		if s, ok := value.(string); ok {
			return protoreflect.ValueOfString(s), nil
		}
	case protoreflect.BytesKind:
		if b, ok := value.([]byte); ok {
			return protoreflect.ValueOfBytes(append([]byte(nil), b...)), nil
		}
	case protoreflect.BoolKind:
		if b, ok := value.(bool); ok {
			return protoreflect.ValueOfBool(b), nil
		}
	case protoreflect.EnumKind:
		if n, ok := asInt64(value); ok {
			return protoreflect.ValueOfEnum(protoreflect.EnumNumber(n)), nil
		}
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind:
		if n, ok := asInt64(value); ok {
			return protoreflect.ValueOfInt32(int32(n)), nil
		}
	case protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind:
		if n, ok := asInt64(value); ok {
			return protoreflect.ValueOfInt64(n), nil
		}
	case protoreflect.Uint32Kind, protoreflect.Fixed32Kind:
		if n, ok := asInt64(value); ok {
			return protoreflect.ValueOfUint32(uint32(n)), nil
		}
	case protoreflect.Uint64Kind, protoreflect.Fixed64Kind:
		if n, ok := asInt64(value); ok {
			return protoreflect.ValueOfUint64(uint64(n)), nil
		}
	}
	return protoreflect.Value{}, fmt.Errorf("unsupported value %T for kind %v", value, fd.Kind())
}

func asInt64(value any) (int64, bool) {
	switch v := value.(type) {
	case int:
		return int64(v), true
	case int32:
		return int64(v), true
	case int64:
		return v, true
	case uint32:
		return int64(v), true
	case uint64:
		return int64(v), true
	}
	return 0, false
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
	case protoreflect.EnumNumber:
		return int64(v)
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
