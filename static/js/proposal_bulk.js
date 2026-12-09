// Progressive enhancement for bulk discarding pending AI proposals on /admin/articles?proposals=1.
// Row checkboxes and the POST form work without JavaScript; this script adds select-all,
// live selected count, empty-submit button disabling, and count-aware confirmation prompts
// (a singular prompt for one proposal, the {n} template otherwise). Only rows the user may discard
// have a checkbox, so select-all selects exactly those rows.
(function () {
  'use strict';

  var form = document.getElementById('proposal-bulk-discard-form');
  if (!form) return;

  var submitBtn = document.getElementById('proposal-bulk-discard-button');
  var selectAll = document.getElementById('proposal-select-all');
  var countEl = document.getElementById('proposal-bulk-count');
  var boxes = Array.prototype.slice.call(document.querySelectorAll('.proposal-bulk-checkbox'));
  if (!boxes.length) return;

  var countTpl = countEl ? (countEl.getAttribute('data-count-template') || '') : '';
  var confirmTpl = form.getAttribute('data-confirm-template') || '';
  var confirmOne = form.getAttribute('data-confirm-one') || '';
  var defaultConfirm = form.getAttribute('data-confirm') || '';

  if (selectAll) selectAll.hidden = false;
  if (countEl && countTpl) countEl.hidden = false;

  function refresh() {
    var selected = boxes.filter(function (box) { return box.checked; }).length;
    if (selectAll) {
      selectAll.checked = boxes.length > 0 && selected === boxes.length;
      selectAll.indeterminate = selected > 0 && selected < boxes.length;
    }
    if (countEl && countTpl) {
      countEl.textContent = countTpl.replace('{n}', String(selected));
    }
    if (submitBtn) {
      submitBtn.disabled = selected === 0;
    }
    if (selected === 1 && confirmOne) {
      form.setAttribute('data-confirm', confirmOne);
    } else if (selected > 0 && confirmTpl) {
      form.setAttribute('data-confirm', confirmTpl.replace('{n}', String(selected)));
    } else if (defaultConfirm) {
      form.setAttribute('data-confirm', defaultConfirm);
    }
  }

  boxes.forEach(function (box) {
    box.addEventListener('change', refresh);
  });

  if (selectAll) {
    selectAll.addEventListener('change', function () {
      boxes.forEach(function (box) { box.checked = selectAll.checked; });
      refresh();
    });
  }

  refresh();
})();
