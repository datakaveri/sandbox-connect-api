package filesconnect

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"sandbox-backend-service/internal/output"
)

// Delivery describes the files of one approved output.
type Delivery struct {
	ReviewPrefix string
	Manifest     output.Manifest
}

// AuthorizeDelivery is the alternative to Publish for workspace delivery: nothing is
// copied on the file server, and the returned token only reads this output.
func (c *Client) AuthorizeDelivery(ctx context.Context, work output.ApprovalWork) (output.DeliveryAuthorization, error) {
	request, err := c.approvalRequest(work)
	if err != nil {
		return output.DeliveryAuthorization{}, err
	}
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			DeliveryToken   string   `json:"deliveryToken"`
			ApprovedFileIDs []string `json:"approvedFileIds"`
		} `json:"data"`
	}
	endpoint := c.baseURL + "/outputs/" + url.PathEscape(work.Output.ID) + "/authorize-delivery"
	if err := c.doJSON(ctx, http.MethodPost, endpoint, request, &response); err != nil {
		return output.DeliveryAuthorization{}, err
	}
	if !response.Success || response.Data.DeliveryToken == "" || !sameFileIDs(request.Files, response.Data.ApprovedFileIDs) {
		return output.DeliveryAuthorization{}, fmt.Errorf("files connect returned an invalid delivery authorization")
	}
	return output.DeliveryAuthorization{Token: response.Data.DeliveryToken, ApprovedFileIDs: response.Data.ApprovedFileIDs}, nil
}

// GetDelivery lists an approved output. The client's token must be the
// output-scoped delivery token returned by AuthorizeDelivery.
func (c *Client) GetDelivery(ctx context.Context, outputID string) (Delivery, error) {
	if !safeSegment(outputID) {
		return Delivery{}, fmt.Errorf("invalid output ID")
	}
	var response struct {
		Success bool `json:"success"`
		Data    struct {
			ReviewPrefix string          `json:"reviewPrefix"`
			Manifest     json.RawMessage `json:"manifest"`
		} `json:"data"`
	}
	if err := c.doJSON(ctx, http.MethodGet, c.baseURL+"/outputs/"+url.PathEscape(outputID)+"/delivery", nil, &response); err != nil {
		return Delivery{}, err
	}
	if !response.Success {
		return Delivery{}, fmt.Errorf("files connect returned an invalid delivery response")
	}
	manifest, err := c.limits.Parse(response.Data.Manifest, response.Data.ReviewPrefix)
	if err != nil {
		return Delivery{}, fmt.Errorf("validate delivery manifest: %w", err)
	}
	return Delivery{ReviewPrefix: response.Data.ReviewPrefix, Manifest: manifest}, nil
}

// DownloadDeliveryFile returns a short-lived URL for one file of an approved output.
func (c *Client) DownloadDeliveryFile(ctx context.Context, outputID, fileID string) (Download, error) {
	if !safeSegment(outputID) || !safeSegment(fileID) {
		return Download{}, fmt.Errorf("output or file identity is unsafe")
	}
	return c.download(ctx, c.baseURL+"/outputs/"+url.PathEscape(outputID)+
		"/delivery/files/"+url.PathEscape(fileID)+"/download")
}
