// Copyright 2016-2024, Pulumi Corporation.

package azure

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	_ "github.com/Azure/azure-sdk-for-go/sdk/azcore/arm/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/pulumi/pulumi/sdk/v3/go/common/util/logging"
)

// BuildUserAgent composes a User Agent string with the provided partner ID.
// see: https://azure.github.io/azure-sdk/general_azurecore.html#telemetry-policy
func BuildUserAgent(partnerID string) (userAgent string) {
	// azure-sdk-for-go sets a user agent string as per the telemetry policy, resembling:
	//   pulumi-azure-native/3.0.0 azsdk-go-azcore/1.0.0 go/1.16.5 (darwin; amd64)
	// Anything we add here will be appended to that.

	// append the CloudShell version to the user agent if it exists
	// https://github.com/Azure/azure-cli/issues/21808
	if azureAgent := os.Getenv("AZURE_HTTP_USER_AGENT"); azureAgent != "" {
		userAgent = strings.TrimSpace(fmt.Sprintf("%s %s", userAgent, azureAgent))
	}

	// Append partner ID, if it's defined.
	if partnerID != "" {
		userAgent = strings.TrimSpace(fmt.Sprintf("%s pid-%s", userAgent, partnerID))
	}

	logging.V(9).Infof("AzureNative User Agent: %s", userAgent)
	return
}

// IsNotFound returns true if the error is a HTTP 404 with a valid Azure "not found" error code, or one without any
// error code or body that demonstrably came from Azure Resource Manager.
// This helps distinguish legitimate Azure "not found" responses from proxy/WAF 404 responses.
func IsNotFound(err error) bool {
	validNotFoundCodes := map[string]bool{
		"NotFound":              true,
		"ResourceNotFound":      true,
		"ResourceGroupNotFound": true,
		// recognize "not found" errors for resources of type:
		// azure-native.authorization.ManagementLockByScope
		"LockNotFound": true,
		// recognize error where a parent of a resource is not found (deleted) and so
		// we consider this resource also to be deleted.
		// This happens for example when deleting a service-bus namespace and trying
		// to refresh a service-bus queue/topic that were within that namespace
		"ParentResourceNotFound": true,
		"EntityNotFound":         true,
		"SubscriptionNotFound":   true,
		"RoleAssignmentNotFound": true,
		// A storage account's PUT is accepted with a 202 and can still fail asynchronously, after
		// which Azure rolls the account back. See pulumi/pulumi-azure-native#4484.
		"StorageAccountNotFound": true,
		// Data Protection backup instances. See pulumi/pulumi-azure-native#4940.
		"UserErrorGenericResourceNotFound": true,
		// Storage sub-resources return service-specific codes. See pulumi/pulumi-azure-native#4841.
		"ContainerNotFound":               true,
		"ShareNotFound":                   true,
		"QueueNotFound":                   true,
		"ManagementPolicyNotFound":        true,
		"BlobInventoryPolicyNotFound":     true,
		"ObjectReplicationPolicyNotFound": true,
		// For resources of type azure-native:sql:DatabaseVulnerabilityAssessmentRuleBaseline
		// See pulumi/pulumi-azure-native#4721 for more details
		"VulnerabilityAssessmentBaselineDoesNotExists": true,
	}

	if responseError, ok := err.(*azcore.ResponseError); ok {
		if responseError.StatusCode == http.StatusNotFound {
			// Check if ErrorCode contains a valid Azure error code
			if validNotFoundCodes[responseError.ErrorCode] {
				return true
			}
			// Some services, such as Postgres administrators, report a missing resource with neither an error code nor
			// a body. Accept that only if ARM routed the response: a proxy/WAF that answers on its own doesn't set this
			// header. HEAD responses never have a body, so there its absence could be hiding a different error.
			// See pulumi/pulumi-azure-native#4964.
			if resp := responseError.RawResponse; responseError.ErrorCode == "" && resp != nil &&
				resp.Header.Get("x-ms-routing-request-id") != "" &&
				(resp.Request == nil || resp.Request.Method != http.MethodHead) {
				if body, err := runtime.Payload(resp); err == nil && len(body) == 0 {
					return true
				}
			}
			logging.V(3).Infof("Received HTTP 404 without valid Azure error code (ErrorCode=%q). "+
				"This may indicate a proxy/WAF response rather than a legitimate Azure resource not found error.",
				responseError.ErrorCode)
			return false
		}
	}

	if responseError, ok := err.(*PulumiAzcoreResponseError); ok {
		if responseError.StatusCode == http.StatusNotFound {
			// Check if ErrorCode contains a valid Azure error code
			if validNotFoundCodes[responseError.ErrorCode] {
				return true
			}
			logging.V(3).Infof("Received HTTP 404 without valid Azure error code (ErrorCode=%q). "+
				"This may indicate a proxy/WAF response rather than a legitimate Azure resource not found error.",
				responseError.ErrorCode)
			return false
		}
	}

	return false
}

// AzureError catches common errors and substitutes them with more user-friendly ones.
func AzureError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errors.New("operation timed out")
	}
	return err
}

// Claims is used to unmarshall the claims from a JWT issued by the Microsoft Identity Platform.
type Claims struct {
	Audience          string   `json:"aud"`
	Issuer            string   `json:"iss"`
	IdentityProvider  string   `json:"idp"`
	ObjectId          string   `json:"oid"`
	Roles             []string `json:"roles"`
	Scopes            string   `json:"scp"`
	Subject           string   `json:"sub"`
	TenantRegionScope string   `json:"tenant_region_scope"`
	TenantId          string   `json:"tid"`
	Version           string   `json:"ver"`

	AppDisplayName string `json:"app_displayname,omitempty"`
	AppId          string `json:"appid,omitempty"`
	IdType         string `json:"idtyp,omitempty"`
}

// ParseClaims retrieves and parses the claims from a JWT issued by the Microsoft Identity Platform.
func ParseClaims(token azcore.AccessToken) (Claims, error) {
	jwt := strings.Split(token.Token, ".")
	if len(jwt) != 3 {
		return Claims{}, errors.New("unexpected token format: does not have 3 parts")
	}

	payload, err := base64.RawURLEncoding.DecodeString(jwt[1])
	if err != nil {
		return Claims{}, err
	}

	var claims Claims
	err = json.Unmarshal(payload, &claims)
	return claims, err
}
