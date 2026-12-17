variable "TAG" {
  default = "latest"
}

variable "IMAGE_NAME" {
  default = "wetransform/smtp-bridge"
}

variable "PUBLISH_VERSION" {
  default = "dev"
}

target "defaults" {
  tags = ["${IMAGE_NAME}:${TAG}"]
}

target "docker-metadata-action" {
  inherits = ["defaults"]
}

target "default" {
  inherits   = ["docker-metadata-action"]
  context    = "./"
  dockerfile = "Dockerfile"
  platforms  = ["linux/amd64"]
  args = {
    VERSION = "${PUBLISH_VERSION}"
  }
}
