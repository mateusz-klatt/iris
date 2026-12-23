/**
 * Whether focus is on no control, but on the body or something else around an element. Browsers
 * leave it there when the control that had focus is disabled or goes away, and Safari also when a
 * button is clicked: it focuses what is around the button instead.
 */
export function focusLost(element: Element): boolean {
  return document.activeElement!.contains(element);
}
