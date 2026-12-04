package bidi

// firefoxAXScript builds a Juggler-shaped accessibility tree from the DOM.
//
// WebDriver BiDi has no native "get full accessibility tree" command, so the
// tree is derived in content JS. The earlier implementation relied on
// `computedRole` / `computedName`, which are Chrome-only Accessibility Object
// Model properties: in Firefox they are undefined, so every node came back
// with an empty role and name and agent-browser's snapshot rendered as
// "(empty page)".
//
// This script derives role and accessible name from the DOM instead, and
// mirrors Chromium's AX semantics closely enough that agent-browser's snapshot
// output matches its Chrome output node for node:
//
//   - roles that take their name from their content (heading, button, link,
//     option, ...) get that name and do NOT emit a separate StaticText child
//   - <label> is exposed as Chromium's "LabelText" role
//   - <select> is a "combobox" whose value is the selected option's label and
//     whose options live under a "MenuListPopup" node
//   - text content is not cached in a plain object: using an element as an
//     object key stringifies it, so every element of the same type collided
//     on one cache entry and every label ended up with the first label's text
//
// The returned shape is Juggler's:
//
//	{"tree": {"role": "...", "name": "...", "children": [...]}}
//
// Extra keys (focusable, level, checked, selected, expanded, value,
// description) are copied into the CDP node's "properties" by the bridge's
// AX adapter.
const firefoxAXScript = `function(){
	var MAX_NODES = 6000;
	var count = 0;

	// Per-document registry that maps the DOM node ids handed out below
	// back to the live elements, so a client can resolve an element ref.
	if (!window.__abAxRegistry) {
		window.__abAxRegistry = { next: 1, nodes: {} };
	}
	var REG = window.__abAxRegistry;

	var SKIP_TAGS = {SCRIPT:1,STYLE:1,NOSCRIPT:1,TEMPLATE:1,HEAD:1,META:1,LINK:1,TITLE:1,BASE:1};

	// Roles whose accessible name comes from their text content.
	var NAME_FROM_CONTENT = {
		heading:1, button:1, link:1, option:1, menuitem:1, menuitemcheckbox:1,
		menuitemradio:1, tab:1, treeitem:1, cell:1, columnheader:1, rowheader:1,
		tooltip:1, switch:1, gridcell:1
	};

	var IMPLICIT_ROLE = {
		A:'link', BUTTON:'button', SUMMARY:'button', SELECT:'combobox',
		TEXTAREA:'textbox', OPTION:'option', LABEL:'LabelText',
		H1:'heading', H2:'heading', H3:'heading', H4:'heading', H5:'heading', H6:'heading',
		IMG:'image', P:'paragraph', UL:'list', OL:'list', LI:'listitem',
		NAV:'navigation', TABLE:'table', TR:'row', TD:'cell', TH:'columnheader',
		FORM:'form', MAIN:'main', HEADER:'banner', FOOTER:'contentinfo',
		SECTION:'region', ARTICLE:'article', LEGEND:'legend',
		DIALOG:'dialog', IFRAME:'iframe', VIDEO:'video', AUDIO:'audio',
		HR:'separator', BLOCKQUOTE:'blockquote', FIELDSET:'group',
		OUTPUT:'status', METER:'meter', PROGRESS:'progressbar', DETAILS:'group',
		FIGURE:'figure'
	};

	var INPUT_ROLE = {
		checkbox:'checkbox', radio:'radio', button:'button', submit:'button',
		reset:'button', image:'button', file:'button', range:'slider',
		number:'spinbutton', search:'searchbox', email:'textbox',
		password:'textbox', tel:'textbox', url:'textbox', text:'textbox',
		hidden:'none'
	};

	// Cache keyed by a unique per-element id. A plain object keyed by the
	// element itself would stringify the key, collapsing every element of the
	// same type into one entry.
	var textCache = new WeakMap();

	function isHidden(el){
		if (!el || el.nodeType !== 1) return true;
		if (SKIP_TAGS[el.tagName]) return true;
		if (el.getAttribute('aria-hidden') === 'true') return true;
		if (el.hasAttribute('hidden')) return true;
		try {
			var cs = el.ownerDocument.defaultView.getComputedStyle(el);
			if (cs && (cs.display === 'none' || cs.visibility === 'hidden')) return true;
		} catch (e) {}
		return false;
	}

	function textOf(el){
		var cached = textCache.get(el);
		if (cached !== undefined) return cached;
		var out = '';
		for (var i = 0; i < el.childNodes.length; i++) {
			var n = el.childNodes[i];
			if (n.nodeType === 3) {
				out += ' ' + n.nodeValue;
			} else if (n.nodeType === 1) {
				if (isHidden(n)) continue;
				out += ' ' + textOf(n);
			}
		}
		var s = out.replace(/\s+/g, ' ').trim();
		textCache.set(el, s);
		return s;
	}

	function labelledByText(el){
		var ids = el.getAttribute('aria-labelledby');
		if (!ids) return '';
		var parts = [];
		var list = ids.split(/\s+/);
		for (var i = 0; i < list.length; i++) {
			var ref = el.ownerDocument.getElementById(list[i]);
			if (ref) {
				var t = textOf(ref);
				if (t) parts.push(t);
			}
		}
		return parts.join(' ').trim();
	}

	function labelFor(el){
		var id = el.getAttribute('id');
		if (!id) return null;
		var lbls = el.ownerDocument.getElementsByTagName('label');
		for (var i = 0; i < lbls.length; i++) {
			if (lbls[i].getAttribute('for') === id) return lbls[i];
		}
		return null;
	}

	// controlFor returns the element a <label> labels, if any.
	function controlFor(labelEl){
		var id = labelEl.getAttribute('for');
		if (id) return labelEl.ownerDocument.getElementById(id);
		if (labelEl.querySelector) return labelEl.querySelector('input, select, textarea');
		return null;
	}

	function roleOf(el){
		var explicit = el.getAttribute('role');
		if (explicit) {
			var r = explicit.trim().split(/\s+/)[0];
			if (r) return r;
		}
		var tag = el.tagName;
		if (tag === 'INPUT') {
			var type = (el.getAttribute('type') || 'text').toLowerCase();
			return INPUT_ROLE[type] || 'textbox';
		}
		if (tag === 'A' && !el.hasAttribute('href')) return 'generic';
		return IMPLICIT_ROLE[tag] || 'generic';
	}

	function nameOf(el, role){
		var tag = el.tagName;

		var by = labelledByText(el);
		if (by) return by;

		var al = el.getAttribute('aria-label');
		if (al && al.trim()) return al.trim();

		if (NAME_FROM_CONTENT[role]) return textOf(el);

		if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') {
			var lbl = labelFor(el);
			if (lbl) {
				var lt = textOf(lbl);
				if (lt) return lt;
			}
			if (el.closest) {
				var wrap = el.closest('label');
				if (wrap) {
					var wt = textOf(wrap);
					if (wt) return wt;
				}
			}
			if (tag === 'INPUT') {
				var type = (el.getAttribute('type') || 'text').toLowerCase();
				if (type === 'button' || type === 'submit' || type === 'reset') {
					return el.value ? String(el.value) : '';
				}
				if (type === 'image') {
					var alt = el.getAttribute('alt');
					return alt ? alt : '';
				}
			}
			var ph = el.getAttribute('placeholder');
			if (ph) return ph;
			var ttl = el.getAttribute('title');
			if (ttl) return ttl;
			return '';
		}

		if (tag === 'IMG') {
			var imgAlt = el.getAttribute('alt');
			if (imgAlt !== null) return imgAlt;
		}

		var t2 = el.getAttribute('title');
		if (t2) return t2;
		return '';
	}

	function isFocusable(el){
		try {
			if (el.matches && el.matches('a[href],button,input,select,textarea,[tabindex],[contenteditable="true"],summary')) {
				return true;
			}
		} catch (e) {}
		return false;
	}

	function build(el){
		if (count > MAX_NODES) return null;
		count++;
		var tag = el.tagName;
		var role = roleOf(el);

		// Chromium does not expose a <label> whose control is a checkbox or
		// radio as its own node: the label text becomes the control's
		// accessible name and the label node disappears.
		if (tag === 'LABEL') {
			var ctrl = controlFor(el);
			if (ctrl) {
				var ctype = (ctrl.getAttribute('type') || '').toLowerCase();
				if (ctype === 'checkbox' || ctype === 'radio') return null;
			}
		}

		var node = { role: role, name: nameOf(el, role), children: [] };

		// Every element node carries a DOM node id, the way Chromium's
		// accessibility tree carries backendDOMNodeId. Clients resolve
		// element refs (@e1) through it, so without it a snapshot produces
		// refs that cannot be used ("AX node has no backendDOMNodeId").
		var axId = REG.next++;
		REG.nodes[axId] = el;
		node.backendNodeId = axId;

		if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') {
			var type = (el.getAttribute('type') || '').toLowerCase();
			if (tag === 'INPUT' && (type === 'checkbox' || type === 'radio')) {
				node.checked = !!el.checked;
			} else if (tag === 'SELECT') {
				var sel = el.options ? el.options[el.selectedIndex] : null;
				node.value = sel ? (sel.text || '').trim() : '';
				node.expanded = false;
			} else {
				node.value = el.value === undefined || el.value === null ? '' : String(el.value);
			}
		}
		if (isFocusable(el)) node.focusable = true;
		if (/^H[1-6]$/.test(tag)) node.level = parseInt(tag.charAt(1), 10);
		var title = el.getAttribute('title');
		if (title && title !== node.name) node.description = title;

		var suppressText = !!NAME_FROM_CONTENT[role];

		for (var i = 0; i < el.childNodes.length; i++) {
			var n = el.childNodes[i];
			if (n.nodeType === 3) {
				if (suppressText) continue;
				// Chromium keeps the original whitespace of a text node
				// ("Wrapped " with its trailing space); only nodes that are
				// entirely whitespace are dropped.
				var raw = n.nodeValue || '';
				if (!raw.replace(/\s+/g, '')) continue;
				node.children.push({ role: 'StaticText', name: raw, children: [] });
				continue;
			}
			if (n.nodeType !== 1) continue;
			if (isHidden(n)) continue;

			// Chromium exposes <select> options under a MenuListPopup node.
			if (tag === 'SELECT' && n.tagName === 'OPTION') {
				continue;
			}

			var child = build(n);
			if (child) node.children.push(child);
		}

		if (tag === 'SELECT') {
			var popup = { role: 'MenuListPopup', name: '', children: [] };
			for (var o = 0; o < el.options.length; o++) {
				var opt = el.options[o];
				if (isHidden(opt)) continue;
				popup.children.push({
					role: 'option',
					name: (opt.text || '').replace(/\s+/g, ' ').trim(),
					selected: !!opt.selected,
					children: []
				});
			}
			if (popup.children.length) node.children.push(popup);
		}

		if (!node.children.length) delete node.children;
		return node;
	}

	try {
		var kids = [];
		var body = document.body;
		if (body) {
			// Chromium's tree exposes the body's children directly under the
			// root; a wrapper node for <body> shows up as a stray "generic".
			for (var i = 0; i < body.childNodes.length; i++) {
				var n = body.childNodes[i];
				if (n.nodeType === 3) {
					var t = (n.nodeValue || '').replace(/\s+/g, ' ').trim();
					if (t) kids.push({ role: 'StaticText', name: t, children: [] });
					continue;
				}
				if (n.nodeType !== 1) continue;
				if (isHidden(n)) continue;
				var child = build(n);
				if (child) kids.push(child);
			}
		}
		return JSON.stringify({ tree: { role: 'document', name: document.title || '', children: kids } });
	} catch (e) {
		return JSON.stringify({ tree: { role: 'document', name: '', children: [] }, error: String(e && e.message ? e.message : e) });
	}
}`
