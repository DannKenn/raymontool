"use strict";
// Copy buttons of the add-system dialog. They stay hidden without JavaScript,
// where clicking a block still selects all of it.
(() => {
	const status = document.getElementById("copy-status");

	// why: navigator.clipboard exists only on https and localhost, and
	// raymontool is usually opened over plain http on the LAN.
	const copyText = async (text) => {
		if (window.isSecureContext && navigator.clipboard) {
			return navigator.clipboard.writeText(text);
		}
		const area = document.createElement("textarea");
		area.value = text;
		document.body.append(area);
		area.select();
		const copied = document.execCommand("copy");
		area.remove();
		if (!copied) {
			throw new Error("copy refused");
		}
	};

	for (const button of document.querySelectorAll(".copy-btn")) {
		let timer = 0;
		button.hidden = false;
		button.addEventListener("click", async () => {
			let copied = true;
			try {
				await copyText(button.previousElementSibling.textContent);
			} catch {
				copied = false;
			}
			button.focus();
			button.classList.toggle("copied", copied);
			status.textContent = copied ? "copied to clipboard" : "copy failed: click the block and press Ctrl+C";
			status.hidden = false;
			clearTimeout(timer);
			timer = setTimeout(() => {
				button.classList.remove("copied");
				status.hidden = true;
			}, 2500);
		});
	}
})();
