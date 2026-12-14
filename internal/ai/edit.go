package ai

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// 本文を直す依頼の意図（EditOptions.Intent）。IntentTranslate は Edit では扱わず、Provider.Translate を使う
// （DeepL を含め全プロバイダーが実装しているため）。
const (
	IntentProofread  = "proofread"
	IntentSimplify   = "simplify"
	IntentStyleCheck = "style-check"
	IntentShorten    = "shorten"
	IntentPolite     = "polite"
	IntentStructure  = "structure"
	IntentTranslate  = "translate"
	// IntentMore* はやり直し用。直前の案をさらにその方向へ書き直す。
	IntentMoreShort  = "more-short"
	IntentMorePolite = "more-polite"
	IntentMorePlain  = "more-plain"
)

// MaxInstructionRunes は自由指示としてプロンプトに入れる上限（文字数）。
const MaxInstructionRunes = 300

var (
	// ErrUnknownIntent は Edit が知らない意図を指定されたことを表す。
	ErrUnknownIntent = errors.New("ai: unknown edit intent")
	// ErrEmptyEditRequest は意図も自由指示も無い依頼を表す。
	ErrEmptyEditRequest = errors.New("ai: edit request needs an intent or an instruction")
)

// EditOptions は本文を直す1回の依頼。
type EditOptions struct {
	Intent        string // Intent* 定数。空なら Instruction だけで直す
	Instruction   string // 自由指示（300字まで・1行にしてから入れる）
	StyleGuide    string // style-check の用字用語ルール（空なら既定）
	BeforeContext string
	AfterContext  string

	// audience は simplify の読者層（Simplify から委ねるときだけ使う。空なら既定）。
	audience string
}

// Editor は本文を直す。NewProvider が返す LLM プロバイダー（Dummy を含む）が満たす。DeepL は満たさない。
type Editor interface {
	Edit(ctx context.Context, text string, opts EditOptions) (*ProofreadResult, error)
}

// IsKnownIntent は intent が本文を直す依頼として受け付ける意図（空・IntentTranslate を含む）かを返す。
func IsKnownIntent(intent string) bool {
	if intent == "" || intent == IntentTranslate {
		return true
	}
	_, ok := editBasePrompts[intent]
	return ok
}

// editFormatRules は新しく足した意図の基本プロンプトに共通する出力形式の指示。
const editFormatRules = "- 解説・前置き・コードブロックの囲みは付けないでください。\n" +
	"- Markdown 記法（見出し・リスト・リンク・画像）と URL はそのまま維持してください。"

// 意図ごとの基本プロンプト（simplify・style-check は書式に読者層・スタイルガイドを入れる）。
const (
	instructionOnlyPrompt = "あなたは書き手の文章を尊重する優秀な編集者です。以下の文章を、ユーザーからの追加指示に従って書き直してください。" +
		"出力は書き直した文章のみを返してください。\n" + editFormatRules
	shortenPrompt = "あなたは文章を簡潔にまとめる編集者です。以下の文章を、要点・事実・数値・固有名詞を保ったまま、短く簡潔に書き直してください。" +
		"出力は書き直した文章のみを返してください。\n" + editFormatRules
	politePrompt = "あなたは文章の言葉づかいを整える編集者です。以下の文章を、内容を変えずに、ていねいで礼儀正しい言い方に書き直してください。" +
		"出力は書き直した文章のみを返してください。\n" + editFormatRules
	structurePrompt = "あなたは文章の構成を整える編集者です。以下の文章の内容は変えずに、見出し・段落・箇条書きを整理して、読みやすい構成に書き直してください。" +
		"出力は書き直した文章のみを返してください。\n" + editFormatRules
	moreShortPrompt = "あなたは文章を簡潔にまとめる編集者です。以下の文章は書き直しの案です。要点・事実・数値・固有名詞を保ったまま、さらに短く書き直してください。" +
		"出力は書き直した文章のみを返してください。\n" + editFormatRules
	morePolitePrompt = "あなたは文章の言葉づかいを整える編集者です。以下の文章は書き直しの案です。内容を変えずに、さらにていねいな言い方に書き直してください。" +
		"出力は書き直した文章のみを返してください。\n" + editFormatRules
	morePlainPrompt = "あなたは分かりやすい文章執筆を支援する編集者です。以下の文章は書き直しの案です。事実・数値・固有名詞を変えずに、さらにやさしい言葉に書き直してください。" +
		"出力は書き直した文章のみを返してください。\n" + editFormatRules
)

// editBasePrompts は意図ごとに基本プロンプトを組み立てる。
var editBasePrompts = map[string]func(EditOptions) string{
	IntentProofread: func(EditOptions) string { return proofreadPrompt },
	IntentSimplify: func(o EditOptions) string {
		return fmt.Sprintf(simplifyPromptFormat, audienceLabel(o.audience))
	},
	IntentStyleCheck: func(o EditOptions) string {
		guide := strings.TrimSpace(o.StyleGuide)
		if guide == "" {
			guide = defaultStyleGuide
		}
		return fmt.Sprintf(styleCheckPromptFormat, truncateRunes(guide, maxStyleGuideRunes))
	},
	IntentShorten:    func(EditOptions) string { return shortenPrompt },
	IntentPolite:     func(EditOptions) string { return politePrompt },
	IntentStructure:  func(EditOptions) string { return structurePrompt },
	IntentMoreShort:  func(EditOptions) string { return moreShortPrompt },
	IntentMorePolite: func(EditOptions) string { return morePolitePrompt },
	IntentMorePlain:  func(EditOptions) string { return morePlainPrompt },
}

// editCommonRules はすべての編集に足す規則（Markdown の保護と、同じ言語の維持）。
const editCommonRules = "- 構文保護トークン（例: `__SORUS_MASK_0__`）は絶対に変更・翻訳・削除せず、そのまま出力してください。\n" +
	"- 指示で言語の変更を求められない限り、入力と同じ言語で出力してください。"

// Edit は opts の意図・自由指示で text を1回だけ書き直し、Proofread と同じ形（書き直し後のテキストと差分）で返す。
// コード・数式・画像などは退避してから AI に渡し、応答で失われていれば ErrProtectedContentMissing を返す。
func (a *assistant) Edit(ctx context.Context, text string, opts EditOptions) (*ProofreadResult, error) {
	system, err := a.editSystemPrompt(ctx, opts)
	if err != nil {
		return nil, err
	}
	masked, restore := MaskAcademicSyntax(text)
	out, err := a.ask(ctx, system, masked)
	if err != nil {
		return nil, err
	}
	cleaned := cleanProofread(masked, out)
	if strings.TrimSpace(cleaned) == "" {
		return nil, ErrEmptyResponse
	}
	improved, err := restore(cleaned)
	if err != nil {
		return nil, err
	}
	return &ProofreadResult{
		OriginalText: text,
		ImprovedText: improved,
		Diffs:        Diff(text, improved),
	}, nil
}

// editSystemPrompt は意図の基本プロンプト＋共通の規則＋文章トーン＋自由指示＋前後の文脈を組み立てる。
func (a *assistant) editSystemPrompt(ctx context.Context, opts EditOptions) (string, error) {
	instruction := userInstructionBlock(opts.Instruction)
	var base string
	switch build, ok := editBasePrompts[opts.Intent]; {
	case ok:
		base = build(opts)
	case opts.Intent != "":
		return "", fmt.Errorf("%w: %q", ErrUnknownIntent, opts.Intent)
	case instruction == "":
		return "", ErrEmptyEditRequest
	default:
		base = instructionOnlyPrompt
	}
	return a.withWritingStyle(ctx, base+"\n"+editCommonRules) +
		instruction + surroundingContextBlock(opts.BeforeContext, opts.AfterContext), nil
}
