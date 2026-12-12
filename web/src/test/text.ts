// sentence matches the element that holds the whole sentence, when the names in it sit in <bdi>
// elements of their own and so are separate text nodes.
export function sentence(text: string | RegExp) {
  return (_: string, element: Element | null) => {
    const content = element?.textContent ?? "";
    return (typeof text === "string" ? content === text : text.test(content)) &&
      element !== null && element.children.length > 0 && Array.from(element.children).every((child) => child.tagName === "BDI");
  };
}
