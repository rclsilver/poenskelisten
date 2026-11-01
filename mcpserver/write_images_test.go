package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/png"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"aunefyren/poenskelisten/controllers"
	"aunefyren/poenskelisten/database"
	"aunefyren/poenskelisten/middlewares"
	"aunefyren/poenskelisten/models"

	"github.com/google/uuid"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

// wishImageDataURI is a small valid PNG as the data URI the image fields take.
func wishImageDataURI(t *testing.T) string {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatalf("failed to encode test image: %v", err)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func wishHasImage(t *testing.T, id string) bool {
	t.Helper()
	exists, err := controllers.CheckIfWishImageExists(uuid.MustParse(id))
	if err != nil {
		t.Fatalf("failed to check the wish image: %v", err)
	}
	return exists
}

func TestWishImageTools(t *testing.T) {
	setupMCPDB(t)
	t.Cleanup(controllers.UseWishImageDir(filepath.Join(t.TempDir(), "wishes")))
	owner := createMCPTestUser(t, "Ada")
	wishlist := createWritableWishlist(t, owner.ID, "Birthday")
	id := wishlist.ID.String()
	picture := wishImageDataURI(t)

	var created wishWriteOut
	writeOK(t, owner.ID, "add_wish", map[string]any{"wishlist_id": id, "name": "Headphones", "image": picture}, &created)
	if !wishHasImage(t, created.ID) {
		t.Fatal("add_wish did not store the image")
	}

	// Replacing keeps an image; deleting removes it.
	writeOK(t, owner.ID, "update_wish", map[string]any{"wish_id": created.ID, "image": picture}, nil)
	if !wishHasImage(t, created.ID) {
		t.Error("update_wish lost the image it replaced")
	}
	writeOK(t, owner.ID, "update_wish", map[string]any{"wish_id": created.ID, "image_delete": true}, nil)
	if wishHasImage(t, created.ID) {
		t.Error("image_delete left the image")
	}

	// Both at once is refused, and so is anything that isn't an image.
	if msg := writeErr(t, owner.ID, "update_wish", map[string]any{"wish_id": created.ID, "image": picture, "image_delete": true}); !strings.Contains(msg, "image_delete") {
		t.Errorf("image with image_delete = %q", msg)
	}
	writeErr(t, owner.ID, "update_wish", map[string]any{"wish_id": created.ID, "image": "not an image"})
	if wishHasImage(t, created.ID) {
		t.Error("a refused image was stored")
	}

	// A refused image on creation leaves no wish behind.
	writeErr(t, owner.ID, "add_wish", map[string]any{"wishlist_id": id, "name": "Keyboard", "image": "data:image/png;base64,AAAA"})
	var count int64
	database.Instance.Model(&models.Wish{}).Where("name = ?", "Keyboard").Count(&count)
	if count != 0 {
		t.Errorf("a wish was created with a refused image")
	}
}

// An image over the account's upload budget is refused before it is decoded
// or anything is written; a wish without one still goes through.
func TestWishImageToolsCountAgainstTheUploadBudget(t *testing.T) {
	setupMCPDB(t)
	t.Cleanup(controllers.UseWishImageDir(filepath.Join(t.TempDir(), "wishes")))
	owner := createMCPTestUser(t, "Ada")
	wishlist := createWritableWishlist(t, owner.ID, "Birthday")
	id := wishlist.ID.String()
	session := startMCPTestServerWithUploads(t, owner.ID, writeScopes, middlewares.NewUploadBudget(1, time.Minute))
	add := func(name, picture string) *sdkmcp.CallToolResult {
		args := map[string]any{"wishlist_id": id, "name": name}
		if picture != "" {
			args["image"] = picture
		}
		result, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{Name: "add_wish", Arguments: args})
		if err != nil {
			t.Fatalf("add_wish failed: %v", err)
		}
		return result
	}

	if result := add("Headphones", wishImageDataURI(t)); result.IsError {
		t.Fatalf("first image refused: %s", firstText(t, result))
	}
	result := add("Keyboard", wishImageDataURI(t))
	if !result.IsError || firstText(t, result) != middlewares.TooManyUploads {
		t.Errorf("second image = %+v, want %q", result.Content, middlewares.TooManyUploads)
	}
	var count int64
	database.Instance.Model(&models.Wish{}).Where("name = ?", "Keyboard").Count(&count)
	if count != 0 {
		t.Error("a wish was created with an image over the budget")
	}
	if result := add("Mouse pad", ""); result.IsError {
		t.Errorf("a wish without an image was refused: %s", firstText(t, result))
	}
}
