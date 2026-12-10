// users（templates/admin/users.html）から外した画面のスクリプト。
(function() {
  document.querySelectorAll('dialog[id^="password-modal-"], dialog[id^="reassign-modal-"], #add-user-modal').forEach(function(d) {
    d.addEventListener('click', function(e) {
      if (e.target === d) d.close();
    });
  });
})();
