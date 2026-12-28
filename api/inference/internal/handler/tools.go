package handler

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/0glabs/0g-serving-broker/common/errors"
	constant "github.com/0glabs/0g-serving-broker/inference/const"
)

// ToolObject is one tool a tool service offers, as GET /v1/tools lists it. It
// carries no price: the router charges for tools, at its own price.
type ToolObject struct {
	ID            string `json:"id"`
	Object        string `json:"object"`
	Name          string `json:"name"`
	MaxUnits      int64  `json:"max_units"`
	Verifiability string `json:"verifiability,omitempty"`
	TeeAttested   bool   `json:"tee_attested"`
	// OwnedBy is service.ownedBy, as on GET /v1/models: the router lists only
	// tools whose owner it recognizes.
	OwnedBy string `json:"owned_by"`
}

// ToolListResponse is the body of GET /v1/tools.
type ToolListResponse struct {
	Object string       `json:"object"`
	Data   []ToolObject `json:"data"`
}

// GetTools lists the tools this tool service offers, in config order: its
// modelPricing entries, or service.model when there are none. Unauthenticated,
// like GET /v1/models.
//
//	@Description  Returns the tools a tool service offers. Registered on tool services only.
//	@ID           getTools
//	@Tags         tools
//	@Produce      json
//	@Router       /tools [get]
//	@Success      200  {object}  ToolListResponse
func (h *Handler) GetTools(ctx *gin.Context) {
	svc, err := h.modelsCtrl.GetCachedService(ctx)
	if err != nil {
		// The route is public, and a chain read's error can carry the RPC URL (with
		// any key in it): log it, answer a fixed 503.
		h.logger.Errorf("get service for tools: %v", err)
		handleBrokerError(ctx, errors.ServiceUnavailable(errors.New("tool list unavailable: the service could not be read from chain")), "")
		return
	}
	cfg := h.modelsCtrl.GetServiceConfig()

	names := []string{cfg.ModelType}
	if cfg.HasMultiModelPricing() {
		names = names[:0]
		for _, e := range cfg.ModelPricing {
			names = append(names, e.Model)
		}
	}
	tools := make([]ToolObject, 0, len(names))
	for _, name := range names {
		tools = append(tools, ToolObject{
			ID:            name,
			Object:        "tool",
			Name:          constant.ToolNames[name],
			MaxUnits:      constant.ToolMaxUnits[name],
			Verifiability: svc.Verifiability,
			TeeAttested:   svc.TeeSignerAcknowledged,
			OwnedBy:       cfg.OwnedBy,
		})
	}
	ctx.JSON(http.StatusOK, ToolListResponse{Object: "list", Data: tools})
}
