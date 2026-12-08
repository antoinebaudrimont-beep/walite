package wa

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"
	"time"

	waAdv "go.mau.fi/whatsmeow/proto/waAdv"
	waE2E "go.mau.fi/whatsmeow/proto/waE2E"
	waTypes "go.mau.fi/whatsmeow/types"
	waEvents "go.mau.fi/whatsmeow/types/events"
)

func TestWhatsmeowSessionStoreCreatesPrivateUnlinkedDevice(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "whatsmeow-session.db")
	client, err := newWhatsmeowConnectionClient(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if client.Linked() {
		t.Fatal("new device unexpectedly linked")
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("second Close=%v", err)
	}

	assertPrivateMode(t, filepath.Dir(path), 0o700)
	assertPrivateMode(t, path, 0o600)
}

func TestWhatsmeowSessionStoreProvidesRealtimeMuteLookup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "whatsmeow-session.db")
	bootstrap, err := newWhatsmeowConnectionClient(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	deviceID := waTypes.NewJID("123456789", waTypes.DefaultUserServer)
	bootstrap.client.Store.ID = &deviceID
	bootstrap.client.Store.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte{},
		AccountSignature:    make([]byte, 64),
		AccountSignatureKey: make([]byte, 32),
		DeviceSignature:     make([]byte, 64),
	}
	if err := bootstrap.client.Store.Save(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := bootstrap.Close(); err != nil {
		t.Fatal(err)
	}

	client, err := newWhatsmeowConnectionClient(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := client.Close(); err != nil {
			t.Errorf("Close=%v", err)
		}
	}()
	if client.realtime.muteLookup == nil {
		t.Fatal("realtime mute lookup was not wired to the session store")
	}
	chat := waTypes.NewJID("123456789", waTypes.GroupServer)
	want := time.Date(2026, 10, 8, 13, 0, 0, 0, time.UTC)
	if err := client.client.Store.ChatSettings.PutMutedUntil(context.Background(), chat, want); err != nil {
		t.Fatal(err)
	}
	got, found, err := client.realtime.muteLookup(context.Background(), chat)
	if err != nil || !found || !got.Equal(want) {
		t.Fatalf("mute lookup=%v found=%t err=%v want=%v", got, found, err, want)
	}
}

func TestWhatsmeowSessionSchema16PreservesLinkedCredentials(t *testing.T) {
	ctx := t.Context()
	// The system's temporary directory can contain a symlink component on macOS.
	directory, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(directory, "whatsmeow-session.db")
	seed, err := newWhatsmeowConnectionClient(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer seed.Close()
	device := seed.client.Store
	id := waTypes.NewJID("123456789", waTypes.DefaultUserServer)
	device.ID = &id
	device.Account = &waAdv.ADVSignedDeviceIdentity{
		Details:             []byte{1, 2, 3},
		AccountSignature:    append([]byte{1}, make([]byte, 63)...),
		AccountSignatureKey: append([]byte{2}, make([]byte, 31)...),
		DeviceSignature:     append([]byte{3}, make([]byte, 63)...),
	}
	if err := device.Save(ctx); err != nil {
		t.Fatal(err)
	}
	chat := waTypes.NewJID("12345", waTypes.GroupServer)
	mutedUntil := time.Unix(1_800_000_000, 0).UTC()
	if err := device.ChatSettings.PutMutedUntil(ctx, chat, mutedUntil); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	// Recreate the v15 shape on this synthetic fixture. Upstream migration 16
	// only adds one column, leaving the linked-device and mute rows untouched.
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `ALTER TABLE whatsmeow_chat_settings DROP COLUMN wasa_root_secret_id;
		UPDATE whatsmeow_version SET version = 15;`); err != nil {
		t.Fatal(err)
	}
	migrated, err := newWhatsmeowConnectionClient(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer migrated.Close()
	got := migrated.client.Store
	if !migrated.Linked() || got.GetJID() != id || got.RegistrationID != device.RegistrationID ||
		!reflect.DeepEqual(got.NoiseKey, device.NoiseKey) || !reflect.DeepEqual(got.IdentityKey, device.IdentityKey) ||
		!reflect.DeepEqual(got.SignedPreKey, device.SignedPreKey) || !reflect.DeepEqual(got.AdvSecretKey, device.AdvSecretKey) ||
		!reflect.DeepEqual(got.Account.GetDetails(), device.Account.GetDetails()) ||
		!reflect.DeepEqual(got.Account.GetAccountSignature(), device.Account.GetAccountSignature()) ||
		!reflect.DeepEqual(got.Account.GetAccountSignatureKey(), device.Account.GetAccountSignatureKey()) ||
		!reflect.DeepEqual(got.Account.GetDeviceSignature(), device.Account.GetDeviceSignature()) {
		t.Fatal("linked-device credentials changed after migration")
	}
	settings, err := got.ChatSettings.GetChatSettings(ctx, chat)
	if err != nil || !settings.Found || !settings.MutedUntil.Equal(mutedUntil) {
		t.Fatal("existing mute changed after migration")
	}
	var version int
	if err := db.QueryRowContext(ctx, `SELECT version FROM whatsmeow_version`).Scan(&version); err != nil || version != 16 {
		t.Fatalf("session schema version = %d, err = %v", version, err)
	}
}

func TestSessionLinkedClosesUnlinkedStoreBeforeReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "private", "whatsmeow-session.db")
	linked, err := SessionLinked(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	if linked {
		t.Fatal("new session unexpectedly linked")
	}
	client, err := newWhatsmeowConnectionClient(context.Background(), path)
	if err != nil {
		t.Fatalf("reopen after probe: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestWhatsmeowEventAdapterSeparatesMessagesFromLifecycle(t *testing.T) {
	receivedAt := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	client := &whatsmeowConnectionClient{
		events:   make(chan protocolEvent, 1),
		realtime: newRealtimeSource(),
		now:      func() time.Time { return receivedAt },
	}
	text := "real text"
	client.handleEvent(&waEvents.Message{
		Info: waTypes.MessageInfo{
			MessageSource: waTypes.MessageSource{Chat: waTypes.NewJID("12345", waTypes.DefaultUserServer)},
			ID:            "message-1",
			Timestamp:     receivedAt.Add(-time.Minute),
		},
		Message: &waE2E.Message{Conversation: &text},
	})
	if got := len(client.events); got != 0 {
		t.Fatalf("message produced %d connection events", got)
	}
	client.realtime.mu.Lock()
	if client.realtime.count != 1 {
		t.Fatalf("message source entries=%d", client.realtime.count)
	}
	client.realtime.mu.Unlock()
	client.handleEvent(&waEvents.Connected{})
	if got := len(client.events); got != 1 {
		t.Fatalf("connected produced %d events", got)
	}
}

func TestWhatsmeowSessionStoreRejectsSymlinkPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix permission test")
	}
	root := t.TempDir()
	realDirectory := filepath.Join(root, "real")
	if err := os.Mkdir(realDirectory, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "linked")
	if err := os.Symlink(realDirectory, link); err != nil {
		t.Fatal(err)
	}
	if _, err := newWhatsmeowConnectionClient(context.Background(), filepath.Join(link, "session.db")); err == nil {
		t.Fatal("symlinked session path accepted")
	}
}

func assertPrivateMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != want {
		t.Fatalf("%s mode=%#o want %#o", path, got, want)
	}
}
