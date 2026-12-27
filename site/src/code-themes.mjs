// The colours of code blocks, from the same tokens as the pages and by the same rules as quarkos's site: comments muted
// and italic, keywords the second accent, strings green, numbers ochre, functions blue, types yellow, attributes cyan.
import { ExpressiveCodeTheme } from '@astrojs/starlight/expressive-code';
import { readFileSync } from 'node:fs';

const tokens = JSON.parse(readFileSync(new URL('../design/tokens.json', import.meta.url), 'utf8'));

function codeTheme(mode) {
  const t = Object.fromEntries(tokens.color.tokens.map((c) => [c.name, c.value[mode]]));
  const rule = (scope, foreground, fontStyle) => ({ scope, settings: { foreground, ...(fontStyle ? { fontStyle } : {}) } });
  return new ExpressiveCodeTheme({
    name: `quarkos-${mode}`,
    type: mode,
    colors: {
      'editor.background': t.canvas,
      'editor.foreground': t.text,
      'editorLineNumber.foreground': t['text-muted'],
      'editor.selectionBackground': t.selection,
      'editorCursor.foreground': t.accent,
      'terminal.ansiRed': t['ansi-red'], 'terminal.ansiGreen': t['ansi-green'], 'terminal.ansiYellow': t['ansi-yellow'],
      'terminal.ansiBlue': t['ansi-blue'], 'terminal.ansiMagenta': t['ansi-magenta'], 'terminal.ansiCyan': t['ansi-cyan'],
    },
    tokenColors: [
      rule(['variable', 'variable.other', 'meta.object-literal.key', 'variable.other.property'], t.text),
      rule(['variable.language', 'support.variable'], t['syntax-number']),
      rule(['variable.parameter'], t.text, 'italic'),
      rule(['keyword', 'storage', 'storage.type', 'storage.modifier', 'keyword.control', 'keyword.operator.new'], t['accent-2']),
      rule(['meta.preprocessor', 'keyword.other.directive', 'punctuation.definition.directive'], t['ansi-cyan']),
      rule(['string', 'string.quoted', 'punctuation.definition.string'], t.success),
      rule(['string.regexp', 'constant.character.escape', 'constant.other.symbol'], t['ansi-cyan']),
      rule(['constant.numeric', 'constant.language', 'constant.character', 'support.constant', 'constant.other'], t['syntax-number']),
      rule(['entity.name.function', 'entity.name.command', 'support.function', 'meta.function-call'], t['ansi-blue']),
      rule(['entity.name.function.macro'], t['ansi-cyan']),
      rule(['entity.name.type', 'entity.name.class', 'entity.name.namespace', 'support.type', 'support.class', 'entity.other.inherited-class'], t['ansi-yellow']),
      rule(['entity.other.attribute-name'], t['ansi-cyan']),
      rule(['entity.name.tag'], t['accent-2']),
      rule(['entity.name.label'], t.accent),
      rule(['keyword.operator'], t.text),
      rule(['punctuation', 'meta.brace'], t['text-muted']),
      rule(['comment', 'punctuation.definition.comment'], t['text-muted'], 'italic'),
      rule(['markup.heading', 'entity.name.section'], t.accent, 'bold'),
      rule(['markup.bold'], t.text, 'bold'), rule(['markup.italic'], t.text, 'italic'),
      rule(['markup.underline.link'], t['ansi-blue'], 'underline'),
      rule(['markup.inline.raw', 'markup.raw'], t.success),
      rule(['markup.quote'], t['text-muted'], 'italic'),
      rule(['markup.inserted'], t.success), rule(['markup.deleted'], t.error), rule(['markup.changed'], t.warning),
    ],
  });
}

export const codeThemes = [codeTheme('dark'), codeTheme('light')];
