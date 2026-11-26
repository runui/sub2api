package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// 无分组的 ollama_cloud 模型发现使用该平台的默认目录。
func TestDefaultModelIDsForPlatform_OllamaCloudReturnsDefaultCatalog(t *testing.T) {
	require.Equal(t, service.DefaultOllamaCloudModelIDs(), defaultModelIDsForPlatform(service.PlatformOllamaCloud))
	require.NotEmpty(t, defaultModelIDsForPlatform(service.PlatformAnthropic))
	for _, id := range defaultModelIDsForPlatform(service.PlatformOllamaCloud) {
		require.NotContains(t, id, "claude")
	}
}

func TestGatewayModels_OllamaCloudGroupListsAllowedModels(t *testing.T) {
	gin.SetMode(gin.TestMode)

	groupID := int64(9201)
	h := newGatewayModelsHandlerForTest(
		&gatewayModelsAccountRepoStub{
			byGroup: map[int64][]service.Account{
				groupID: {
					{
						ID:          1,
						Platform:    service.PlatformOllamaCloud,
						Type:        service.AccountTypeAPIKey,
						Credentials: map[string]any{},
						Extra:       map[string]any{service.OllamaCloudAllowedModelsExtraKey: []any{"gpt-oss:120b"}},
					},
				},
			},
		},
	)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		Group: &service.Group{ID: groupID, Platform: service.PlatformOllamaCloud},
	})

	h.Models(c)

	require.Equal(t, http.StatusOK, rec.Code)
	var got gatewayModelsResponseForTest
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Equal(t, []string{"gpt-oss:120b"}, modelIDsForTest(got.Data))
}

func TestGatewayModels_OllamaCloudGroupWithoutListReturnsEmptyCatalog(t *testing.T) {
	gin.SetMode(gin.TestMode)

	groupID := int64(9202)
	h := newGatewayModelsHandlerForTest(
		&gatewayModelsAccountRepoStub{
			byGroup: map[int64][]service.Account{
				groupID: {
					{ID: 1, Platform: service.PlatformOllamaCloud, Type: service.AccountTypeAPIKey, Credentials: map[string]any{}},
				},
			},
		},
	)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		Group: &service.Group{ID: groupID, Platform: service.PlatformOllamaCloud},
	})

	h.Models(c)

	require.Equal(t, http.StatusOK, rec.Code)
	var got gatewayModelsResponseForTest
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Empty(t, got.Data)
}

func TestGatewayModels_CompositeIncludesConfiguredOllamaModels(t *testing.T) {
	gin.SetMode(gin.TestMode)

	groupID := int64(9203)
	h := newGatewayModelsHandlerForTest(
		&gatewayModelsAccountRepoStub{byGroup: map[int64][]service.Account{
			groupID: {{
				ID:       1,
				Platform: service.PlatformOllamaCloud,
				Type:     service.AccountTypeAPIKey,
				Extra:    map[string]any{service.OllamaCloudAllowedModelsExtraKey: []any{"gpt-oss:120b"}},
			}},
		}},
	)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	c.Set(string(middleware2.ContextKeyAPIKey), &service.APIKey{
		Group: &service.Group{ID: groupID, Platform: service.PlatformComposite},
	})

	h.Models(c)

	require.Equal(t, http.StatusOK, rec.Code)
	var got gatewayModelsResponseForTest
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	require.Equal(t, []string{"gpt-oss:120b"}, modelIDsForTest(got.Data))
}
