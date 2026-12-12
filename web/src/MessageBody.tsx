import type { ReactNode } from "react";
import { useTranslation } from "react-i18next";
import ReactMarkdown, { type Components } from "react-markdown";
import remarkBreaks from "remark-breaks";
import remarkGfm from "remark-gfm";

import { markdownUrlTransform } from "./markdown";
import { useScrollTabStop } from "./useScrollTabStop";

const remarkPlugins = [remarkGfm, remarkBreaks];

function CodeBlock({ children }: { children?: ReactNode }) {
  const { t } = useTranslation();
  const { ref, tabStop } = useScrollTabStop<HTMLPreElement>();
  return <pre ref={ref} tabIndex={tabStop} aria-label={t("markdown.codeBlock")}>{children}</pre>;
}

function TableRegion({ children }: { children?: ReactNode }) {
  const { t } = useTranslation();
  const { ref, tabStop } = useScrollTabStop<HTMLElement>();
  return (
    <section ref={ref} className="markdown-table-scroll" tabIndex={tabStop} aria-label={t("markdown.table")}>
      <table>{children}</table>
    </section>
  );
}

const components: Components = {
  h1({ children }) {
    return <h2>{children}</h2>;
  },
  h2({ children }) {
    return <h3>{children}</h3>;
  },
  h3({ children }) {
    return <h4>{children}</h4>;
  },
  h4({ children }) {
    return <h5>{children}</h5>;
  },
  h5({ children }) {
    return <h6>{children}</h6>;
  },
  h6({ children }) {
    return <h6>{children}</h6>;
  },
  a({ href, children, title }) {
    if (href === undefined) {
      return <span className="markdown-rejected-link">{children}</span>;
    }
    return (
      <a href={href} title={title} rel="noreferrer">
        {children}
      </a>
    );
  },
  img({ src, alt, title }) {
    if (src === undefined) {
      return <span className="markdown-image-alt">{alt}</span>;
    }
    return <img src={src} alt={alt} title={title} />;
  },
  pre({ children }) {
    return <CodeBlock>{children}</CodeBlock>;
  },
  table({ children }) {
    return <TableRegion>{children}</TableRegion>;
  },
};

export function MessageBody({ body }: { body: string }) {
  return (
    <div className="message-body">
      <ReactMarkdown
        remarkPlugins={remarkPlugins}
        urlTransform={markdownUrlTransform}
        components={components}
      >
        {body}
      </ReactMarkdown>
    </div>
  );
}
