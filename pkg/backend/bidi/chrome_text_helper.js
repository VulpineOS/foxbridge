// chrome_text_helper.js
//
// A Chrome-compatible innerText for a single element.
//
// Firefox and Chrome disagree about one thing in innerText: the text of
// <option> elements.
//
//   Chrome : select.innerText === "Vanilla\nChocolate\nStrawberry"
//   Firefox: select.innerText === ""
//
// Firefox renders a <select> as a closed dropdown, so the option labels are
// not part of the rendered text and innerText skips them. Chrome includes
// them, both on the <select> itself and in an ancestor's innerText.
//
// agent-browser reads text with
//
//     function() { return this.innerText || this.textContent || ''; }
//
// so without this the `get text` command silently loses every dropdown
// label.
//
// The helper is installed into the page as `window.__abChromeInnerText` and
// the bridge rewrites text-reading calls to use it.
//
// Exported as a function EXPRESSION so it can be inlined into a
// callFunctionOn declaration without touching the page's globals.

function (el) {
  if (!el || el.nodeType !== 1) return (el && (el.innerText || el.textContent)) || '';

  // An element that is not rendered has no innerText in Chrome either.
  // Returning "" lets agent-browser's `|| this.textContent` fallback kick
  // in, exactly as it does on Chrome.
  if (!el.getClientRects || !el.getClientRects().length) return '';

  // A <select> on its own: Chrome lists the option labels.
  if (el.tagName === 'SELECT') {
    var opts = el.options || [];
    var out = [];
    for (var i = 0; i < opts.length; i++) {
      var t = (opts[i].textContent || '').trim();
      if (t) out.push(t);
    }
    return out.join('\n');
  }

  // No <select> inside: Firefox's own innerText already matches Chrome.
  var selects = el.querySelectorAll ? el.querySelectorAll('select') : [];
  if (!selects.length) return el.innerText || el.textContent || '';

  // The element contains a <select>, so Firefox's innerText omits the
  // option labels that Chrome includes. Recompute: clone the element, swap
  // each <select> for a <span> holding the option labels, render the clone
  // off-screen next to the original (so page CSS still applies and the text
  // wraps the same way) and read its innerText.
  //
  // The clone is inert - cloneNode copies no event listeners and runs no
  // scripts - and the holder is removed again immediately.
  var clone;
  try {
    clone = el.cloneNode(true);
  } catch (e) {
    return el.innerText || el.textContent || '';
  }

  var cloneSelects = clone.querySelectorAll ? clone.querySelectorAll('select') : [];
  for (var k = 0; k < cloneSelects.length; k++) {
    var sel = cloneSelects[k];
    var span = document.createElement('span');
    var selOpts = sel.options || [];
    for (var j = 0; j < selOpts.length; j++) {
      if (j) span.appendChild(document.createElement('br'));
      span.appendChild(document.createTextNode((selOpts[j].textContent || '').trim()));
    }
    if (sel.parentNode) sel.parentNode.replaceChild(span, sel);
  }

  var holder = document.createElement('div');
  var rect = el.getBoundingClientRect();
  holder.style.cssText = 'position:absolute;left:-99999px;top:0;white-space:inherit;';
  if (rect && rect.width) holder.style.width = rect.width + 'px';
  holder.appendChild(clone);

  var parent = el.parentNode;
  try {
    if (parent) parent.appendChild(holder);
    else document.body.appendChild(holder);
    return clone.innerText;
  } catch (e2) {
    return el.innerText || el.textContent || '';
  } finally {
    try { holder.remove(); } catch (e3) {}
  }
}
