package mcpserver

import (
	"aunefyren/poenskelisten/controllers"
	"aunefyren/poenskelisten/database"
	"aunefyren/poenskelisten/logger"
	"aunefyren/poenskelisten/middlewares"
	"aunefyren/poenskelisten/models"
	"aunefyren/poenskelisten/utilities"
	"context"
	"errors"
	"fmt"
	"image"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// The write tools hold wishes to the same rules as the web app's wish endpoints
// (controllers/wish.go), so a wish added by an assistant can't be one the web
// app would have refused: only the wishlist's owner or a collaborator may change
// it, a name has at least five characters and is unique on its wishlist, a link
// is an absolute http(s) URL, and text shown to other users carries no markup
// characters. They are stricter than the web app in a few places, where the
// web app is to follow (#174): a name's length counts characters rather than
// bytes, names are unique ignoring case, and a price can't be negative.

const scopeWishlistsWrite = "mcp:wishlists.write"

type addWishArgs struct {
	WishlistID string   `json:"wishlist_id" jsonschema:"the ID of the wishlist to add the wish to (from list_wishlists)"`
	Name       string   `json:"name" jsonschema:"the name of the wish: at least five characters, and not already used on this wishlist (ignoring case)"`
	Note       string   `json:"note,omitempty" jsonschema:"an optional note, such as a size or a colour"`
	URL        string   `json:"url,omitempty" jsonschema:"an optional http or https link to the item"`
	Price      *float64 `json:"price,omitempty" jsonschema:"an optional price, zero or more"`
	// CategoryName is resolved like the web form's category field.
	CategoryName string `json:"category_name,omitempty" jsonschema:"an optional category: an existing one on the wishlist is reused by name, otherwise it is created"`
	Image        string `json:"image,omitempty" jsonschema:"an optional picture as a base64 data URI (data:image/jpeg;base64,... or data:image/png;base64,...), at most 10 MB decoded"`
}

type updateWishArgs struct {
	WishID       string   `json:"wish_id" jsonschema:"the ID of the wish to change (from list_wishes)"`
	Name         *string  `json:"name,omitempty" jsonschema:"a new name; leave it out to keep the current one"`
	Note         *string  `json:"note,omitempty" jsonschema:"a new note; an empty string removes the note"`
	URL          *string  `json:"url,omitempty" jsonschema:"a new http or https link; an empty string removes the link"`
	Price        *float64 `json:"price,omitempty" jsonschema:"a new price, zero or more"`
	ClearPrice   bool     `json:"clear_price,omitempty" jsonschema:"true removes the price; can't be combined with price"`
	CategoryName *string  `json:"category_name,omitempty" jsonschema:"move the wish to this category, created if needed; an empty string takes it out of its category"`
	Image        *string  `json:"image,omitempty" jsonschema:"set or replace the picture: a base64 data URI (data:image/jpeg;base64,... or data:image/png;base64,...), at most 10 MB decoded"`
	ImageDelete  bool     `json:"image_delete,omitempty" jsonschema:"true removes the wish's picture; can't be combined with image"`
}

type deleteWishArgs struct {
	WishID string `json:"wish_id" jsonschema:"the ID of the wish to delete (from list_wishes)"`
}

// wishWriteOut is what add_wish and update_wish return: the wish, its
// wishlist and its category. Claims are left out, since only owners and
// collaborators get here and they must not learn about them.
type wishWriteOut struct {
	wishOut
	WishlistID string `json:"wishlist_id"`
	Category   string `json:"category,omitempty"`
}

func newWishWriteOut(w models.Wish) wishWriteOut {
	out := wishWriteOut{wishOut: newWishOut(w), WishlistID: w.WishlistID.String()}
	if w.CategoryID != nil {
		if category, err := database.GetWishCategoryByID(*w.CategoryID); err == nil && category != nil {
			out.Category = category.Name
		}
	}
	return out
}

type deletedWishOut struct {
	ID      string `json:"id"`
	Deleted bool   `json:"deleted"`
}

// errWishlistNotAccessible is the one answer for a wishlist that doesn't exist
// and one the caller may not change, so a tool call can't be used to find out
// which wishlist IDs exist.
var errWishlistNotAccessible = errors.New("wishlist not found or not accessible")

// errWishNotAccessible does the same for wishes.
var errWishNotAccessible = errors.New("wish not found or not accessible")

// wishDeletedNotifier tells the claimers of a wish delete_wish removed; tests
// replace it.
var wishDeletedNotifier = controllers.NotifyWishDeleted

// wishWriter runs add_wish and update_wish. A tool call carrying an image
// counts against the same per-account budget as the web routes that take one.
type wishWriter struct {
	uploads *middlewares.UploadBudget
}

// decodeImage counts an image against the caller's upload budget, then
// checks it; a refused upload is never decoded.
func (w wishWriter) decodeImage(ctx context.Context, userID uuid.UUID, tool string, dataURI string) (image.Image, error) {
	if !w.uploads.Allow(userID, tool) {
		return nil, errors.New(middlewares.TooManyUploads)
	}
	return controllers.DecodeImageUpload(ctx, userID, dataURI)
}

func registerWriteTools(server *mcp.Server, uploads *middlewares.UploadBudget) {
	writer := wishWriter{uploads: uploads}

	mcp.AddTool(server, &mcp.Tool{
		Name:        "add_wish",
		Description: "Add a wish to a wishlist you own or collaborate on. Provide the wishlist_id (from list_wishlists) and a name of at least five characters; note, url, price, category_name and a picture (image, as a base64 data URI) are optional. Returns the new wish.",
	}, writer.addWish)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "update_wish",
		Description: "Change a wish's name, note, link, price or category. Provide the wish_id (from list_wishes) and only the fields to change: an empty note, url or category_name removes it, clear_price removes the price, image sets or replaces the picture and image_delete removes it. Returns the updated wish.",
	}, writer.updateWish)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "delete_wish",
		Description: "Delete a wish from a wishlist. Provide the wish_id (from list_wishes). If someone had claimed it, they are told by e-mail when the server has e-mail set up.",
	}, deleteWish)
}

func (w wishWriter) addWish(ctx context.Context, _ *mcp.CallToolRequest, args addWishArgs) (*mcp.CallToolResult, any, error) {
	userID, err := requireScope(ctx, scopeWishlistsWrite)
	if err != nil {
		return nil, nil, err
	}

	wishlistID, err := utilities.ParseID(strings.TrimSpace(args.WishlistID))
	if err != nil {
		return nil, nil, errors.New("invalid wishlist_id")
	}

	if err := requireWishlistEditor(userID, wishlistID); err != nil {
		return nil, nil, err
	}

	name := strings.TrimSpace(args.Name)
	note := strings.TrimSpace(args.Note)
	wishURL := strings.TrimSpace(args.URL)
	if err := validateWishName(name); err != nil {
		return nil, nil, err
	}
	if err := validateWishText("note", note); err != nil {
		return nil, nil, err
	}
	if err := validateWishURL(wishURL); err != nil {
		return nil, nil, err
	}
	if err := validateWishPrice(args.Price); err != nil {
		return nil, nil, err
	}

	// Decoded before anything is written, so a refused image leaves no wish
	// behind.
	var wishImage image.Image
	if args.Image != "" {
		wishImage, err = w.decodeImage(ctx, userID, "add_wish", args.Image)
		if err != nil {
			return nil, nil, err
		}
	}

	unique, err := database.VerifyUniqueWishNameInWishlistIgnoringCase(name, wishlistID, uuid.Nil)
	if err != nil {
		logger.Log.Error("Failed to verify unique wish name. Error: " + err.Error())
		return nil, nil, errors.New("failed to check the wish name")
	} else if !unique {
		return nil, nil, errors.New("there is already a wish with that name on this wishlist")
	}

	categoryID, categoryError, err := controllers.ResolveWishCategoryForWish(wishlistID, userID, nil, args.CategoryName)
	if err != nil {
		logger.Log.Error("Failed to resolve wish category. Error: " + err.Error())
		return nil, nil, errors.New("failed to resolve the category")
	} else if categoryError != "" {
		return nil, nil, errors.New("invalid category_name: " + categoryError)
	}

	wish := models.Wish{
		OwnerID:    userID,
		WishlistID: wishlistID,
		Name:       name,
		Note:       note,
		URL:        wishURL,
		Price:      args.Price,
		CategoryID: categoryID,
	}
	wish.ID = uuid.New()

	created, err := database.CreateWishInDB(wish)
	if err != nil {
		logger.Log.Error("Failed to create wish. Error: " + err.Error())
		return nil, nil, errors.New("failed to save the wish")
	}
	if wishImage != nil {
		if err := controllers.StoreWishImage(created.ID, wishImage); err != nil {
			logger.Log.Error("Failed to store wish image. Error: " + err.Error())
			return nil, nil, errors.New("the wish was added but its picture could not be saved")
		}
	}
	return jsonResult(newWishWriteOut(created)), nil, nil
}

func (w wishWriter) updateWish(ctx context.Context, _ *mcp.CallToolRequest, args updateWishArgs) (*mcp.CallToolResult, any, error) {
	userID, err := requireScope(ctx, scopeWishlistsWrite)
	if err != nil {
		return nil, nil, err
	}

	wishID, err := utilities.ParseID(strings.TrimSpace(args.WishID))
	if err != nil {
		return nil, nil, errors.New("invalid wish_id")
	}

	if args.ClearPrice && args.Price != nil {
		return nil, nil, errors.New("give either price or clear_price, not both")
	}
	if args.ImageDelete && args.Image != nil && *args.Image != "" {
		return nil, nil, errors.New("give either image or image_delete, not both")
	}
	if err := validateWishPrice(args.Price); err != nil {
		return nil, nil, err
	}

	wish, err := loadEditableWish(userID, wishID)
	if err != nil {
		return nil, nil, err
	}

	var wishImage image.Image
	if args.Image != nil && *args.Image != "" {
		wishImage, err = w.decodeImage(ctx, userID, "update_wish", *args.Image)
		if err != nil {
			return nil, nil, err
		}
	}

	if args.Name != nil {
		name := strings.TrimSpace(*args.Name)
		if name != wish.Name {
			if err := validateWishName(name); err != nil {
				return nil, nil, err
			}
			unique, err := database.VerifyUniqueWishNameInWishlistIgnoringCase(name, wish.WishlistID, wish.ID)
			if err != nil {
				logger.Log.Error("Failed to verify unique wish name. Error: " + err.Error())
				return nil, nil, errors.New("failed to check the wish name")
			} else if !unique {
				return nil, nil, errors.New("there is already a wish with that name on this wishlist")
			}
			wish.Name = name
		}
	}

	if args.Note != nil {
		note := strings.TrimSpace(*args.Note)
		if err := validateWishText("note", note); err != nil {
			return nil, nil, err
		}
		wish.Note = note
	}

	if args.URL != nil {
		wishURL := strings.TrimSpace(*args.URL)
		if err := validateWishURL(wishURL); err != nil {
			return nil, nil, err
		}
		wish.URL = wishURL
	}

	if args.ClearPrice {
		wish.Price = nil
	} else if args.Price != nil {
		wish.Price = args.Price
	}

	previousCategoryID := wish.CategoryID
	if args.CategoryName != nil {
		categoryID, categoryError, err := controllers.ResolveWishCategoryForWish(wish.WishlistID, userID, nil, *args.CategoryName)
		if err != nil {
			logger.Log.Error("Failed to resolve wish category. Error: " + err.Error())
			return nil, nil, errors.New("failed to resolve the category")
		} else if categoryError != "" {
			return nil, nil, errors.New("invalid category_name: " + categoryError)
		}
		wish.CategoryID = categoryID
	}

	updated, err := database.UpdateWishInDB(*wish)
	if err != nil {
		logger.Log.Error("Failed to update wish. Error: " + err.Error())
		return nil, nil, errors.New("failed to save the wish")
	}

	if wishImage != nil {
		if err := controllers.StoreWishImage(updated.ID, wishImage); err != nil {
			logger.Log.Error("Failed to store wish image. Error: " + err.Error())
			return nil, nil, errors.New("the wish was updated but its picture could not be saved")
		}
	} else if args.ImageDelete {
		if err := controllers.DeleteWishImage(updated.ID); err != nil {
			logger.Log.Error("Failed to delete wish image. Error: " + err.Error())
			return nil, nil, errors.New("the wish was updated but its picture could not be removed")
		}
	}

	// Like the web app, drop the category the wish left if it is now empty.
	if previousCategoryID != nil && (updated.CategoryID == nil || *previousCategoryID != *updated.CategoryID) {
		controllers.CleanupWishCategoryIfEmpty(*previousCategoryID)
	}
	return jsonResult(newWishWriteOut(updated)), nil, nil
}

func deleteWish(ctx context.Context, _ *mcp.CallToolRequest, args deleteWishArgs) (*mcp.CallToolResult, any, error) {
	userID, err := requireScope(ctx, scopeWishlistsWrite)
	if err != nil {
		return nil, nil, err
	}

	wishID, err := utilities.ParseID(strings.TrimSpace(args.WishID))
	if err != nil {
		return nil, nil, errors.New("invalid wish_id")
	}

	wish, err := loadEditableWish(userID, wishID)
	if err != nil {
		return nil, nil, err
	}

	// Deleting disables the wish, as the web app does, so its claims and
	// history stay behind for the claimer notification below.
	wish.Enabled = false
	deleted, err := database.UpdateWishInDB(*wish)
	if err != nil {
		logger.Log.Error("Failed to delete wish. Error: " + err.Error())
		return nil, nil, errors.New("failed to delete the wish")
	}

	// The wish is already gone from its wishlist, so tidying up after it only
	// logs a failure instead of reporting the delete as failed.
	if deleted.CategoryID != nil {
		controllers.CleanupWishCategoryIfEmpty(*deleted.CategoryID)
	}
	if err := controllers.DeleteWishImage(deleted.ID); err != nil {
		logger.Log.Error("Failed to delete image of deleted wish. Error: " + err.Error())
	}
	wishDeletedNotifier(deleted)

	return jsonResult(deletedWishOut{ID: deleted.ID.String(), Deleted: true}), nil, nil
}

// requireWishlistEditor checks that the user may change the wishes on a
// wishlist: its owner or one of its collaborators, as in the web app. Both
// checks only match a wishlist that hasn't been deleted.
func requireWishlistEditor(userID uuid.UUID, wishlistID uuid.UUID) error {
	owns, err := database.VerifyUserOwnershipToWishlist(userID, wishlistID)
	if err != nil {
		logger.Log.Error("Failed to verify ownership of wishlist. Error: " + err.Error())
		return errors.New("failed to check access to the wishlist")
	} else if owns {
		return nil
	}

	collaborates, err := database.VerifyWishlistCollaboratorToWishlist(wishlistID, userID)
	if err != nil {
		logger.Log.Error("Failed to verify wishlist collaborator status. Error: " + err.Error())
		return errors.New("failed to check access to the wishlist")
	} else if !collaborates {
		return errWishlistNotAccessible
	}
	return nil
}

// loadEditableWish returns an enabled wish the user may change. A wish that
// doesn't exist, was deleted, or is on a wishlist the user can't change all
// get the same error.
func loadEditableWish(userID uuid.UUID, wishID uuid.UUID) (*models.Wish, error) {
	wish, err := database.GetWishByWishID(wishID)
	if err != nil {
		logger.Log.Error("Failed to get wish. Error: " + err.Error())
		return nil, errors.New("failed to load the wish")
	} else if wish == nil {
		return nil, errWishNotAccessible
	}

	if err := requireWishlistEditor(userID, wish.WishlistID); errors.Is(err, errWishlistNotAccessible) {
		return nil, errWishNotAccessible
	} else if err != nil {
		return nil, err
	}
	return wish, nil
}

func validateWishName(name string) error {
	if utf8.RuneCountInString(name) < 5 {
		return errors.New("the name of the wish must be five or more characters")
	}
	return validateWishText("name", name)
}

// validateWishText applies the check the web app's `text` sanitize tag does:
// wish text is shown to other users, so it may not carry markup characters.
func validateWishText(field string, value string) error {
	if valid, requirements := utilities.ValidateTextCharacters(value); !valid {
		return fmt.Errorf("invalid %s: %s", field, requirements)
	}
	return nil
}

func validateWishPrice(price *float64) error {
	if price != nil && *price < 0 {
		return errors.New("invalid price: it can't be negative")
	}
	return nil
}

func validateWishURL(wishURL string) error {
	if wishURL == "" {
		return nil
	}
	if err := validateWishText("url", wishURL); err != nil {
		return err
	}
	if !controllers.IsValidWishURL(wishURL) {
		return errors.New("invalid url: it must be an absolute http or https link")
	}
	return nil
}
