// Resources that take a few seconds to create, so the apply progress view
// (spinners, progress bar, ETA) is visible in demos. The last one runs 6 s
// past the others, long enough for the bar's stall highlight to show.
// Provisioners only run on create, so plan/refresh stays fast.

resource "terraform_data" "slow" {
  count = 4
  input = "slow-${count.index}"

  provisioner "local-exec" {
    command = "sleep ${count.index == 3 ? 11 : count.index * 2 + 1}"
  }
}
