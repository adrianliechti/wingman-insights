import { describe, expect, it } from 'vitest'
import { fmtModelName } from './format'

describe('fmtModelName', () => {
  it.each([
    ['eu.anthropic.claude-opus-5-5', 'Opus 5.5'],
    ['Eu.anthropic.claude Opus 5.5', 'Opus 5.5'],
    ['global.anthropic.claude-sonnet-5-5', 'Sonnet 5.5'],
    ['anthropic.claude-haiku-5-5', 'Haiku 5.5'],
    ['anthropic/claude-opus-5-5', 'Claude Opus 5.5'],
    ['openai/gpt-5.5', 'GPT 5.5'],
  ])('formats %s as %s', (model, label) => {
    expect(fmtModelName(model)).toBe(label)
  })
})
