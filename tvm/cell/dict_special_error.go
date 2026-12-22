package cell

// DictSpecialCellError is ErrDictHasSpecialCells with the cell that raised it:
// a dictionary walk loaded a special cell where it needs an ordinary node.
// Every special cell fails the walk alike; the cell is carried for a caller
// that has to tell a proof boundary — content a proof left out — from a cell
// that is special in the tree itself.
type DictSpecialCellError struct {
	// Kind names the dictionary flavour in the message.
	Kind string
	// Cell is the special cell as the walk loaded it.
	Cell *Cell
}

func (e *DictSpecialCellError) Error() string {
	return e.Kind + " " + ErrDictHasSpecialCells.Error()
}

func (e *DictSpecialCellError) Unwrap() error {
	return ErrDictHasSpecialCells
}
