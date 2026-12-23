package responses

import (
	"context"

	"github.com/MoeForge/moego/ojson"
	. "github.com/router-for-me/CLIProxyAPI/v8/internal/constant"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/interfaces"
	translatorcommon "github.com/router-for-me/CLIProxyAPI/v8/internal/translator/common"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

func init() {
	sdktranslator.Default().RegisterModelOnlyResponse(
		sdktranslator.FromString(OpenaiResponse),
		sdktranslator.FromString(Codex),
		ConvertOpenAIResponsesRequestToCodex,
		interfaces.TranslateResponse{
			Stream:    ConvertCodexResponseToOpenAIResponses,
			NonStream: ConvertCodexResponseToOpenAIResponsesNonStream,
		},
	)
	sdktranslator.RegisterRequestDoc(
		sdktranslator.FromString(OpenaiResponse),
		sdktranslator.FromString(Codex),
		func(ctx context.Context, req sdktranslator.RequestEnvelope) sdktranslator.RequestDocEnvelope {
			if translatorcommon.IsModelInput(ctx) {
				return sdktranslator.RequestDocEnvelope{Format: req.Format, Model: req.Model, Stream: req.Stream, ModelInfo: req.ModelInfo, Doc: ojson.NewDoc(convertOpenAIResponsesModelInput(req.Body))}
			}
			return ConvertOpenAIResponsesRequestToCodexDoc(ctx, req)
		},
	)
}
