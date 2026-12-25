package whatsapp

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mdp/qrterminal"
	"go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/store"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types/events"
	waLog "go.mau.fi/whatsmeow/util/log"
)

// Client wraps the WhatsApp client with additional functionality
type Client struct {
	*whatsmeow.Client
	logger            waLog.Logger
	mediaRetries      sync.Map // messageID (string) -> chan *events.MediaRetry
	mediaRetryTimeout time.Duration
	folderKeys        sync.Map // chat JID (string) -> store/media folder key (string)
}

// refreshWAVersion fetches the current WhatsApp Web version and updates whatsmeow's
// global WAVersion only when the fetched version is strictly newer than the built-in one.
// Fetch errors are non-fatal so offline or transient failures fall back to the built-in version.
func refreshWAVersion(ctx context.Context, logger waLog.Logger, fetch func(context.Context) (*store.WAVersionContainer, error)) {
	builtIn := store.GetWAVersion()
	ver, err := fetch(ctx)
	if err != nil {
		logger.Warnf("Failed to fetch latest WhatsApp Web version (using built-in %s): %v", builtIn.String(), err)
		return
	}
	if ver != nil && !ver.IsZero() && builtIn.LessThan(*ver) {
		store.SetWAVersion(*ver)
		logger.Infof("Updated WhatsApp Web version from %s to %s", builtIn.String(), ver.String())
		return
	}
	logger.Infof("Using WhatsApp Web version %s", builtIn.String())
}

// NewClient creates a new WhatsApp client instance
func NewClient(logger waLog.Logger) (*Client, error) {
	// Create database connection for storing session data
	dbLog := waLog.Stdout("Database", "INFO", true)

	storeDir := os.Getenv("STORE_DIR")
	if storeDir == "" {
		storeDir = "store"
	}

	// Create directory for database if it doesn't exist
	if err := os.MkdirAll(storeDir, 0755); err != nil {
		return nil, fmt.Errorf("failed to create store directory: %v", err)
	}

	dbPath := filepath.Join(storeDir, "whatsapp.db")
	dsn := fmt.Sprintf("file:%s?_foreign_keys=on&_busy_timeout=5000", dbPath)

	container, err := sqlstore.New(context.Background(), "sqlite3", dsn, dbLog)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %v", err)
	}

	// Get device store - This contains session information
	deviceStore, err := container.GetFirstDevice(context.Background())
	if err != nil {
		if err == sql.ErrNoRows {
			// No device exists, create one
			deviceStore = container.NewDevice()
			logger.Infof("Created new device")
		} else {
			return nil, fmt.Errorf("failed to get device: %v", err)
		}
	}

	// Refresh WhatsApp Web client version before connecting (falls back to built-in on failure)
	versionCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	refreshWAVersion(versionCtx, logger, func(ctx context.Context) (*store.WAVersionContainer, error) {
		return whatsmeow.GetLatestVersion(ctx, nil)
	})

	// Create client instance
	client := whatsmeow.NewClient(deviceStore, logger)
	if client == nil {
		return nil, fmt.Errorf("failed to create WhatsApp client")
	}

	return &Client{
		Client: client,
		logger: logger,
	}, nil
}

// Connect establishes connection to WhatsApp with QR code handling if needed
func (c *Client) Connect() error {
	if c.Store.ID == nil {
		// No ID stored, this is a new client, need to pair with phone
		qrChan, err := c.GetQRChannel(context.Background())
		if err != nil {
			return fmt.Errorf("failed to get QR channel: %w", err)
		}
		if err := c.Client.Connect(); err != nil {
			return fmt.Errorf("failed to connect: %v", err)
		}

		// Print QR code for pairing with phone
		paired := false
		for evt := range qrChan {
			switch evt.Event {
			case "code":
				fmt.Println("\nScan this QR code with your WhatsApp app:")
				qrterminal.GenerateHalfBlock(evt.Code, qrterminal.L, os.Stdout)
			case "success":
				paired = true
			case "error":
				return fmt.Errorf("QR pairing error: %w", evt.Error)
			default:
				return fmt.Errorf("QR pairing ended before success: %s", evt.Event)
			}
			if paired {
				break
			}
		}
		if !paired {
			return fmt.Errorf("QR channel closed before pairing succeeded")
		}
		fmt.Println("\nSuccessfully connected and authenticated!")
	} else {
		// Already logged in, just connect
		if err := c.Client.Connect(); err != nil {
			return fmt.Errorf("failed to connect: %v", err)
		}
	}

	// Wait a moment for connection to stabilize
	time.Sleep(2 * time.Second)

	if !c.IsConnected() {
		return fmt.Errorf("failed to establish stable connection")
	}

	c.logger.Infof("✓ Connected to WhatsApp!")
	return nil
}

// DeleteSessionIfExists deletes the device session from the database if a valid device ID exists.
// If the device ID is nil (not yet paired or already deleted), it skips database deletion and returns nil.
func (c *Client) DeleteSessionIfExists(ctx context.Context) error {
	if c == nil || c.Client == nil || c.Store == nil {
		return nil
	}
	if c.Store.ID != nil {
		if err := c.Store.Delete(ctx); err != nil {
			return fmt.Errorf("failed to delete session: %w", err)
		}
		c.logger.Infof("Session deleted successfully")
		return nil
	}
	c.logger.Warnf("No active session to delete (device not yet paired or ID is nil)")
	return nil
}

// HandleConnectionEvent processes connection-level events like ClientOutdated, LoggedOut, and ConnectFailure.
// onExit callback is invoked when the application should exit due to permanent disconnection or logout.
func (c *Client) HandleConnectionEvent(ctx context.Context, evt interface{}, onExit func(int)) {
	switch v := evt.(type) {
	case *events.Connected:
		c.logger.Infof("Connected to WhatsApp")

	case *events.LoggedOut:
		c.logger.Warnf("Device logged out. Deleting session and exiting to generate new QR code on restart...")
		if err := c.DeleteSessionIfExists(ctx); err != nil {
			c.logger.Errorf("Failed to delete session after logout: %v", err)
		}
		if onExit != nil {
			onExit(1)
		}

	case *events.ClientOutdated:
		c.logger.Errorf("Client version %s is outdated (405). Preserving session and exiting so restart can refresh WhatsApp Web version (upgrade whatsmeow if this persists)...", store.GetWAVersion().String())
		if onExit != nil {
			onExit(1)
		}

	case *events.ConnectFailure:
		c.logger.Errorf("Connection failure: %v (reason: %s)", v.Reason, v.Message)
	}
}

// HandleMediaRetry dispatches incoming MediaRetry events to waiting download goroutines
func (c *Client) HandleMediaRetry(evt *events.MediaRetry) {
	if evt == nil {
		return
	}
	msgID := string(evt.MessageID)
	if val, ok := c.mediaRetries.Load(msgID); ok {
		if ch, ok := val.(chan *events.MediaRetry); ok {
			select {
			case ch <- evt:
			default:
			}
		}
	}
}

// RegisterMediaRetryWaiter registers a listener channel for a message ID's retry notification
func (c *Client) RegisterMediaRetryWaiter(messageID string) chan *events.MediaRetry {
	ch := make(chan *events.MediaRetry, 1)
	c.mediaRetries.Store(messageID, ch)
	return ch
}

// UnregisterMediaRetryWaiter cleans up a waiter channel for a message ID
func (c *Client) UnregisterMediaRetryWaiter(messageID string) {
	c.mediaRetries.Delete(messageID)
}

// SetMediaRetryTimeout sets how long a download waits for the phone to answer a media retry
func (c *Client) SetMediaRetryTimeout(d time.Duration) {
	c.mediaRetryTimeout = d
}

// MediaRetryTimeout returns the media retry wait, defaulting to 30 seconds
func (c *Client) MediaRetryTimeout() time.Duration {
	if c.mediaRetryTimeout <= 0 {
		return defaultMediaRetryTimeout
	}
	return c.mediaRetryTimeout
}
