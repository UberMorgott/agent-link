import MarkdownIt from 'markdown-it'

// Release notes written on GitHub and the messages of agents, some of them on
// other computers: untrusted text. Raw HTML is off (markdown-it escapes it as
// text), images are off (nothing loads from a remote host) and a link opens
// only http, https and mailto, in a new tab that is not handed this page.
// A line break stays one, as on GitHub; a bare name (README.md) is no link.
const md = new MarkdownIt({ html: false, linkify: true, breaks: true }).disable('image')
md.linkify.set({ fuzzyLink: false })
md.validateLink = (url) => /^(https?|mailto):/i.test(url)

const renderLinkOpen = md.renderer.rules.link_open
  ?? ((tokens, idx, options, _env, self) => self.renderToken(tokens, idx, options))
md.renderer.rules.link_open = (tokens, idx, options, env, self) => {
  tokens[idx].attrSet('target', '_blank')
  tokens[idx].attrSet('rel', 'noopener noreferrer')
  return renderLinkOpen(tokens, idx, options, env, self)
}

// A wide table scrolls in its own box.
md.renderer.rules.table_open = () => '<div class="md-table"><table>\n'
md.renderer.rules.table_close = () => '</table></div>\n'
// The page's CSP refuses style attributes: a column's alignment goes by align.
for (const cell of ['th_open', 'td_open']) {
  md.renderer.rules[cell] = (tokens, idx, options, _env, self) => {
    const align = /text-align:(\w+)/.exec(String(tokens[idx].attrGet('style')))?.[1]
    if (align) tokens[idx].attrs = [['align', align]]
    return self.renderToken(tokens, idx, options)
  }
}

export function renderMarkdown(src: string): string {
  return md.render(src)
}
