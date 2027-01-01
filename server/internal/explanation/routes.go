package explanation

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/Rahmannugar/macro-terminal/server/internal/ai"
	"github.com/Rahmannugar/macro-terminal/server/internal/openapi"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func RegisterRoutes(router gin.IRoutes, service *Service) {
	router.POST("/api/v1/articles/:id/explain", explainArticle(service))
	router.POST("/api/v1/calendar-events/:id/explain", explainCalendarEvent(service))
}

type explanationJSON struct {
	Text string `json:"text" example:"The Federal Reserve held its benchmark rate unchanged, keeping policy restrictive as inflation eases slowly."`
}

type explanationResponse struct {
	Explanation explanationJSON `json:"explanation"`
}

// @Summary Explain one article with AI.
// @Description Generates a contextual explanation of the article from its enrichment, graph entities, affected asset pairs, story cluster, related coverage, and knowledge terms. Completed answers persist until the source changes. Accept application/x-ndjson for incremental delta lines followed by a done line with the saved text. An error line or early disconnect means the response is incomplete.
// @Tags articles
// @Param id path string true "Article id (UUID)."
// @Success 200 {object} explanationResponse "The explanation."
// @Failure 400 {object} openapi.Error "The request was malformed."
// @Failure 404 {object} openapi.Error "The article does not exist."
// @Failure 500 {object} openapi.Error "The request could not be completed."
// @Failure 503 {object} openapi.Error "The explanation service is unavailable."
// @Router /api/v1/articles/{id}/explain [post]
func explainArticle(service *Service) gin.HandlerFunc {
	return explain("article", service.explainArticle)
}

// @Summary Explain one calendar event with AI.
// @Description Generates a contextual explanation of the calendar event from its indicator, values, linked entities, affected asset pairs, and recent related coverage. Completed answers persist until the source changes. Accept application/x-ndjson for incremental delta lines followed by a done line with the saved text. An error line or early disconnect means the response is incomplete.
// @Tags calendar
// @Param id path string true "Calendar event id (UUID)."
// @Success 200 {object} explanationResponse "The explanation."
// @Failure 400 {object} openapi.Error "The request was malformed."
// @Failure 404 {object} openapi.Error "The calendar event does not exist."
// @Failure 500 {object} openapi.Error "The request could not be completed."
// @Failure 503 {object} openapi.Error "The explanation service is unavailable."
// @Router /api/v1/calendar-events/{id}/explain [post]
func explainCalendarEvent(service *Service) gin.HandlerFunc {
	return explain("calendar event", service.explainEvent)
}

func explain(kind string, run func(context.Context, uuid.UUID, ai.Emit) (explanationResponse, error)) gin.HandlerFunc {
	return func(ctx *gin.Context) {
		id, err := uuid.Parse(ctx.Param("id"))
		if err != nil {
			writeFailure(ctx, http.StatusBadRequest, "invalid_id", "The "+kind+" id must be a UUID.")
			return
		}
		ctx.Writer.Header().Add("Vary", "Accept")
		ctx.Header("Cache-Control", "no-store, no-transform")
		stream := ctx.GetHeader("Accept") == "application/x-ndjson"
		var emit ai.Emit
		if stream {
			ctx.Header("X-Accel-Buffering", "no")
			emit = func(text string) error {
				ctx.Header("Content-Type", "application/x-ndjson")
				if err := json.NewEncoder(ctx.Writer).Encode(gin.H{"delta": text}); err != nil {
					return err
				}
				ctx.Writer.Flush()
				return nil
			}
		}
		response, err := run(ctx.Request.Context(), id, emit)
		if err != nil && !errors.Is(err, ErrNotFound) {
			slog.ErrorContext(ctx.Request.Context(), "explanation failed", "kind", kind, "error", err)
		}
		switch {
		case err != nil && ctx.Writer.Written():
			_ = json.NewEncoder(ctx.Writer).Encode(gin.H{"error": "Explanation interrupted. Try again."})
		case errors.Is(err, ErrNotFound):
			writeFailure(ctx, http.StatusNotFound, "not_found", "The "+kind+" does not exist.")
		case errors.Is(err, ErrUnavailable):
			writeFailure(ctx, http.StatusServiceUnavailable, "explanation_unavailable", "The explanation service is not available right now.")
		case err != nil:
			writeFailure(ctx, http.StatusInternalServerError, "internal_error", "The request could not be completed.")
		case stream:
			ctx.Header("Content-Type", "application/x-ndjson")
			_ = json.NewEncoder(ctx.Writer).Encode(gin.H{"done": true, "text": response.Explanation.Text})
		default:
			ctx.JSON(http.StatusOK, response)
		}
	}
}

func writeFailure(ctx *gin.Context, status int, code, message string) {
	ctx.JSON(status, openapi.Error{Error: openapi.ErrorDetail{Code: code, Message: message}})
}
