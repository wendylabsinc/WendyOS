package twin

import (
	"testing"
	"time"
)

func TestRecallKeepsUnmappedSightingsSeparateFromRoomPositions(t *testing.T) {
	directory := t.TempDir()
	store, err := NewStore(directory)
	if err != nil {
		t.Fatal(err)
	}
	room := saveLocalizeTestRoom(t, store, "Office", false)
	frame := room.Site.ID + "/" + room.Site.ModelRevision
	at := time.Unix(1700000000, 0)
	if err := store.SaveObject(frame, "blue chair", RoomObject{X: 2, Z: 1, SeenUnix: at.Unix()}); err != nil {
		t.Fatal(err)
	}
	for _, offset := range []time.Duration{time.Minute, time.Second} {
		if err := store.saveVisualSighting("go2-a", "blue chair", at.Add(offset)); err != nil {
			t.Fatal(err)
		}
	}
	store, err = NewStore(directory)
	if err != nil {
		t.Fatal(err)
	}
	r, err := store.recallObject("go2-a", "chair", "")
	if err != nil || r.CameraSeen == nil || !r.CameraSeen.Equal(at.Add(time.Minute)) || r.Mapped == nil || r.Mapped.X != 2 {
		t.Fatal(r, err)
	}
	r, err = store.recallObject("go2-b", "chair", "")
	if err != nil || r.CameraSeen != nil || r.Mapped == nil {
		t.Fatal("crossed cameras or lost shared map", r, err)
	}
	r, err = store.recallObject("go2-a", "chair", "Kitchen")
	if err != nil || r.Mapped != nil || r.CameraSeen != nil {
		t.Fatal("invented a room for an unlocalized sighting", r, err)
	}
	if err := store.SaveObject(frame, "red chair", RoomObject{SeenUnix: at.Unix()}); err != nil {
		t.Fatal(err)
	}
	r, err = store.recallObject("go2-a", "chair", "")
	if err != nil || len(r.Choices) != 2 || r.Mapped != nil || r.CameraSeen != nil {
		t.Fatal("merged descriptions", r, err)
	}
	room, err = store.Get(room.Site.ID)
	if err != nil {
		t.Fatal(err)
	}
	room.Removed = true
	if _, err = store.Put(room); err != nil {
		t.Fatal(err)
	}
	r, err = store.recallObject("go2-a", "chair", "Office")
	if err != nil || r.Mapped != nil || r.MatchingRooms != 0 {
		t.Fatal("recalled a removed map", r, err)
	}
}
