(function () {
  var root = document.documentElement;
  var toggle = document.getElementById("theme-toggle");
  var favicon = document.getElementById("site-favicon");

  function currentTheme() {
    return root.dataset.theme === "dark" ? "dark" : "light";
  }

  function applyTheme(theme, persist) {
    root.dataset.theme = theme;
    if (favicon) favicon.setAttribute("href", "assets/trees-favicon-" + theme + ".svg");
    if (persist) {
      try {
        localStorage.setItem("trees-theme", theme);
      } catch (_) {}
    }
    syncToggle();
  }

  function syncToggle() {
    if (!toggle) return;
    var next = currentTheme() === "dark" ? "light" : "dark";
    var label = "Switch to " + next + " theme";
    toggle.setAttribute("aria-label", label);
    toggle.title = label;
  }

  if (toggle) {
    syncToggle();
    toggle.addEventListener("click", function () {
      applyTheme(currentTheme() === "dark" ? "light" : "dark", true);
    });
  }

  if (window.matchMedia) {
    var media = window.matchMedia("(prefers-color-scheme: dark)");
    var onSchemeChange = function (event) {
      var saved = null;
      try {
        saved = localStorage.getItem("trees-theme");
      } catch (_) {}
      if (saved !== "dark" && saved !== "light") {
        applyTheme(event.matches ? "dark" : "light", false);
      }
    };
    if (media.addEventListener) media.addEventListener("change", onSchemeChange);
    else if (media.addListener) media.addListener(onSchemeChange);
  }

  function copyText(text) {
    if (navigator.clipboard && window.isSecureContext) {
      return navigator.clipboard.writeText(text);
    }
    return new Promise(function (resolve, reject) {
      var area = document.createElement("textarea");
      area.value = text;
      area.setAttribute("readonly", "");
      area.style.position = "fixed";
      area.style.top = "-1000px";
      area.style.opacity = "0";
      document.body.appendChild(area);
      area.select();
      var ok = false;
      try {
        ok = document.execCommand("copy");
      } catch (_) {}
      area.remove();
      if (ok) resolve();
      else reject(new Error("copy failed"));
    });
  }

  document.querySelectorAll(".copy-btn").forEach(function (button) {
    button.addEventListener("click", function () {
      var shell = button.closest(".code-shell");
      var code = shell ? shell.querySelector("pre code") : null;
      if (!code) return;
      var text = code.textContent
        .split("\n")
        .map(function (line) {
          return line.replace(/^\$\s?/, "");
        })
        .join("\n")
        .trimEnd();
      var label = button.querySelector("span");
      var original = label ? label.textContent : "";
      copyText(text)
        .then(function () {
          button.classList.add("copied");
          if (label) label.textContent = "Copied";
          clearTimeout(button._copyTimer);
          button._copyTimer = setTimeout(function () {
            button.classList.remove("copied");
            if (label) label.textContent = original;
          }, 1600);
        })
        .catch(function () {
          if (label) label.textContent = "Copy failed";
          clearTimeout(button._copyTimer);
          button._copyTimer = setTimeout(function () {
            if (label) label.textContent = original;
          }, 1600);
        });
    });
  });

  var header = document.getElementById("site-header");
  if (header) {
    var onScroll = function () {
      header.classList.toggle("scrolled", window.scrollY > 8);
    };
    onScroll();
    window.addEventListener("scroll", onScroll, { passive: true });
  }

  root.classList.add("js");
  var revealItems = Array.prototype.slice.call(document.querySelectorAll(".reveal"));
  if ("IntersectionObserver" in window && revealItems.length) {
    var observer = new IntersectionObserver(
      function (entries) {
        entries.forEach(function (entry) {
          if (entry.isIntersecting) {
            entry.target.classList.add("in");
            observer.unobserve(entry.target);
          }
        });
      },
      { rootMargin: "0px 0px -8% 0px", threshold: 0.05 }
    );
    revealItems.forEach(function (item) {
      var siblings = item.parentElement
        ? Array.prototype.filter.call(item.parentElement.children, function (child) {
            return child.classList.contains("reveal");
          })
        : [item];
      var index = siblings.indexOf(item);
      if (index > 0) item.style.transitionDelay = Math.min(index, 5) * 55 + "ms";
      observer.observe(item);
    });
  } else {
    revealItems.forEach(function (item) {
      item.classList.add("in");
    });
  }
})();
