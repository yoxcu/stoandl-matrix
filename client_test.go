package main

import (
	"context"
	"testing"

	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestHistorySenderIsTheGroupRoomOnly(t *testing.T) {
	if got := historySender("Book club", false); got != "Book club" {
		t.Fatalf("a group room groups under its name, got %q", got)
	}
	if got := historySender("Alice", true); got != "" {
		t.Fatalf("a direct chat sends no sender (the title, the person, groups), got %q", got)
	}
	if got := historySender("", false); got != "" {
		t.Fatalf("a room without a name sends none, got %q", got)
	}
}

func testClient(markReadOnView bool) *MatrixClient {
	m := NewMatrixClient(context.Background(), nil, config{markReadOnView: markReadOnView, logLevel: "info"})
	m.cli = &mautrix.Client{UserID: "@me:example.org"}
	m.items["item1"] = target{room: "!room:example.org", event: "$e1"}
	return m
}

func receipt(evt id.EventID, user id.UserID) event.ReceiptEventContent {
	return event.ReceiptEventContent{evt: {event.ReceiptTypeRead: {user: {}}}}
}

func TestViewedMarksReadOnlyWhenOn(t *testing.T) {
	if _, ok := testClient(false).claimView("item1"); ok {
		t.Fatal("mark_read_on_view off sends no receipt")
	}
	m := testClient(true)
	if _, ok := m.claimView("unknown"); ok {
		t.Fatal("an item this extension didn't send has nothing to mark")
	}
	tgt, ok := m.claimView("item1")
	if !ok || tgt.event != "$e1" {
		t.Fatalf("the shown message is marked read, got %v %v", tgt, ok)
	}
	if _, ok := m.claimView("item1"); ok {
		t.Fatal("opening it again sends no second receipt")
	}
}

func TestOwnReceiptFromTheWristKeepsTheRoomOnTheWatch(t *testing.T) {
	m := testClient(true)
	m.claimView("item1")
	if m.readElsewhere(receipt("$e1", "@me:example.org")) {
		t.Fatal("the echo of the wrist's own receipt must not clear the message being read")
	}
	if !m.readElsewhere(receipt("$e1", "@me:example.org")) {
		t.Fatal("only the one echo is skipped: a later receipt for it is a read elsewhere")
	}
	if !m.readElsewhere(receipt("$e2", "@me:example.org")) {
		t.Fatal("a receipt of ours for another event is a read elsewhere")
	}
	if m.readElsewhere(receipt("$e2", "@alice:example.org")) {
		t.Fatal("someone else's receipt is not ours")
	}
}
