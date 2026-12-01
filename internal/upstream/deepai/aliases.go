package deepai

// Compatibility aliases: protocol contracts and domain types have moved to internal/model.
//
// Why keep this layer: deepai internals (client / checkin / sse) reference these symbols by bare name,
// and renaming would mix an 800-line diff into a "pure move". These aliases are **zero-cost**
// (type aliases create no new type, constant aliases fold at compile time, functions bind via var),
// and new code should depend on internal/model directly — see docs/server-split-plan.md.
//
// Rule of thumb: deepai keeps only "how to send requests"; the **definitions** of Account / Model / error vocabulary / constants
// live in model, and deepai is just its first user.

import "autodeepai/internal/core/model"

type (
	HTTPError    = model.HTTPError
	Model        = model.Model
	Credentials  = model.Credentials
	CheckIn      = model.CheckIn
	Allowance    = model.Allowance
	UsageSummary = model.UsageSummary
	Account      = model.Account
	Registration = model.Registration
)

const (
	LaneVersion             = model.LaneVersion
	AppVersion              = model.AppVersion
	DesktopUserAgent        = model.DesktopUserAgent
	HeaderKeyName           = model.HeaderKeyName
	HeaderLane              = model.HeaderLane
	HeaderMachine           = model.HeaderMachine
	HeaderAffinity          = model.HeaderAffinity
	HeaderInstance          = model.HeaderInstance
	HeaderCheckIn           = model.HeaderCheckIn
	HeaderBeacon            = model.HeaderBeacon
	HeaderProof             = model.HeaderProof
	CodeSessionBusy         = model.CodeSessionBusy
	CodeLaneUnsupported     = model.CodeLaneUnsupported
	CodeSocialLogin         = model.CodeSocialLogin
	CodeMachineRequired     = model.CodeMachineRequired
	CodeEmailUnverified     = model.CodeEmailUnverified
	CodeAuthRequired        = model.CodeAuthRequired
	CodeInvalidAPIKey       = model.CodeInvalidAPIKey
	CodeInvalidReq          = model.CodeInvalidReq
	CodeCheckInRefused      = model.CodeCheckInRefused
	CodeTheosExhausted      = model.CodeTheosExhausted
	CodeNotDeepAICodeMsg    = model.CodeNotDeepAICodeMsg
	CodeNotAcceptedMsg      = model.CodeNotAcceptedMsg
	StatusBlocked           = model.StatusBlocked
	StatusError             = model.StatusError
	ErrorStaleAfter         = model.ErrorStaleAfter
	ModelBasePath           = model.ModelBasePath
	PathModels              = model.PathModels
	PathChat                = model.PathChat
	PathResponses           = model.PathResponses
	PathTheos               = model.PathTheos
	PathWebSearch           = model.PathWebSearch
	PathFindService         = model.PathFindService
	PathSessionsList        = model.PathSessionsList
	PathSessionsGet         = model.PathSessionsGet
	PathSessionsDel         = model.PathSessionsDel
	PathSessionsSave        = model.PathSessionsSave
	PathSessionsSaveRecords = model.PathSessionsSaveRecords
	PathSessionTurn         = model.PathSessionTurn
	PathSignIn              = model.PathSignIn
	PathExchange            = model.PathExchange
	PathExchangeV2          = model.PathExchangeV2
	PathUsageSummary        = model.PathUsageSummary
	PathSpeechToText        = model.PathSpeechToText
	PathAttachments         = model.PathAttachments
	PathAttachmentsGet      = model.PathAttachmentsGet
	PathGravityDisplay      = model.PathGravityDisplay
	PathGravityImpression   = model.PathGravityImpression
	DefaultOrigin           = model.DefaultOrigin
	AlternateOrigin         = model.AlternateOrigin
	DefaultModel            = model.DefaultModel
)

var (
	IsSocialLoginRequired = model.IsSocialLoginRequired
	IsCheckInRefused      = model.IsCheckInRefused
	Transient             = model.Transient
	AccountReady          = model.AccountReady
	AccountDegraded       = model.AccountDegraded
	RandomHex             = model.RandomHex
	RandomToken           = model.RandomToken
	KeyFingerprint        = model.KeyFingerprint
	ShortHash             = model.ShortHash
	DefaultModelEntry     = model.DefaultModelEntry
	SignInOrigin          = model.SignInOrigin
)
