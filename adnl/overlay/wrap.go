package overlay

import (
	"github.com/xssnick/tonutils-go/tl"
)

func UnwrapMessage(data tl.Serializable) (tl.Serializable, []byte) {
	if arr, ok := data.([]tl.Serializable); ok && len(arr) > 1 {
		switch q := arr[0].(type) {
		case Message:
			return arr[1], q.Overlay
		case MessageWithExtra:
			return arr[1], q.Overlay
		}
	}
	return nil, nil
}

func UnwrapQuery(data tl.Serializable) (tl.Serializable, []byte) {
	if arr, ok := data.([]tl.Serializable); ok && len(arr) > 1 {
		switch q := arr[0].(type) {
		case Query:
			return arr[1], q.Overlay
		case QueryWithExtra:
			return arr[1], q.Overlay
		}
	}
	return nil, nil
}

func WrapQuery(id []byte, data tl.Serializable) tl.Serializable {
	return []tl.Serializable{Query{Overlay: id}, data}
}

func WrapMessage(id []byte, data tl.Serializable) tl.Serializable {
	return []tl.Serializable{Message{Overlay: id}, data}
}
